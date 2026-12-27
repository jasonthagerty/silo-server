package epg

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

var longID = strings.Repeat("long.", livetv.MaxKeyBytes/5+20) + "example"

// TestCollectorKeepsProgramsOfEveryDocumentShape pins what a refresh keeps
// while it reads: every program of a guide channel a lineup channel could
// map to, by id, by id without case, by name or by override, whether the
// document lists all channels first or each before its own programs or
// after them, and none of a guide channel no lineup channel could map to.
//
//nolint:misspell // the format names a program's element "programme"
func TestCollectorKeepsProgramsOfEveryDocumentShape(t *testing.T) {
	now := utc("2026-12-07T20:00:00Z")
	at := now.Format("20060102150405")
	end := now.Add(time.Hour).Format("20060102150405")
	channel := func(id, name string) string {
		return `<channel id="` + id + `"><display-name>` + name + `</display-name></channel>`
	}
	program := func(id string) string {
		return `<programme start="` + at + `" stop="` + end + `" channel="` + id + `"><title>` + id + `</title></programme>`
	}
	mappable := []livetv.MappableChannel{
		{ID: "1", GuideID: "byid.example", Enabled: true},
		{ID: "2", GuideID: "BYCASE.example", Enabled: true},
		{ID: "3", Name: "By Name", Enabled: true},
		{ID: "4", Current: livetv.GuideMapping{GuideSourceID: "g", ChannelKey: "pinned.example", Match: livetv.GuideMatchOverride}, Enabled: true},
		{ID: "5", GuideID: "elsewhere.example", Current: livetv.GuideMapping{GuideSourceID: "other", ChannelKey: "x", Match: livetv.GuideMatchID}, Enabled: true},
		{ID: "6", GuideID: "late.example", Enabled: true},
		// Longer than a key may be: both sides are bounded alike.
		{ID: "7", GuideID: longID, Enabled: true},
		// Turned off: matched, and nothing of it is kept.
		{ID: "8", GuideID: "off.example"},
	}
	ids := []string{"byid.example", "bycase.example", "named.example", "pinned.example", "elsewhere.example", "nobody.example", longID, "off.example"}
	names := map[string]string{"named.example": "By-Name"}
	nameOf := func(id string) string {
		if name, ok := names[id]; ok {
			return name
		}
		return "Channel " + id
	}
	var channelsFirst, interleaved strings.Builder
	for _, id := range ids {
		channelsFirst.WriteString(channel(id, nameOf(id)))
		interleaved.WriteString(channel(id, nameOf(id)) + program(id))
	}
	for _, id := range ids {
		channelsFirst.WriteString(program(id))
	}
	late := program("late.example") + channel("late.example", "Late")
	want := []string{"byid.example", "bycase.example", "named.example", "pinned.example", "late.example", livetv.BoundKey(longID)}
	for shape, body := range map[string]string{"channels first": channelsFirst.String() + late, "interleaved": interleaved.String() + late} {
		collect := newCollector(livetv.GuideSource{ID: "g"}, mappable, now)
		if _, _, err := (&Parser{}).ParseCounted(t.Context(), strings.NewReader(`<?xml version="1.0"?><tv>`+body+`</tv>`), collect); err != nil {
			t.Fatalf("%s: %v", shape, err)
		}
		var kept []string
		for p := range collect.drain {
			kept = append(kept, p.ChannelKey)
		}
		slices.Sort(kept)
		sorted := slices.Sorted(slices.Values(want))
		if !slices.Equal(kept, sorted) || collect.unmapped != 3 {
			t.Errorf("%s: kept %v, %d left out; want %v and the three no lineup channel that is on can map to", shape, kept, collect.unmapped, sorted)
		}
	}
}

// TestALateNameDoesNotPublishPartOfAChannel lists a channel, its first
// program, then the channel again with a name a lineup channel has, then
// its second program. The first program was dropped while reading, so
// matching by the late name would publish half the channel and delete the
// rest; the late name does not count for matching, and nothing of the
// channel is published by it.
//
//nolint:misspell // the format names a program's element "programme"
func TestALateNameDoesNotPublishPartOfAChannel(t *testing.T) {
	now := utc("2026-12-07T20:00:00Z")
	program := func(at time.Time) string {
		return `<programme start="` + at.Format("20060102150405") + `" stop="` + at.Add(time.Hour).Format("20060102150405") + `" channel="k.example"><title>t</title></programme>`
	}
	doc := `<?xml version="1.0"?><tv><channel id="k.example"><display-name>Nobody</display-name></channel>` + program(now) +
		`<channel id="k.example"><display-name>By Name</display-name></channel>` + program(now.Add(time.Hour)) + `</tv>`
	mappable := []livetv.MappableChannel{{ID: "1", Name: "By Name"}}
	collect := newCollector(livetv.GuideSource{ID: "g"}, mappable, now)
	if _, _, err := (&Parser{}).ParseCounted(t.Context(), strings.NewReader(doc), collect); err != nil {
		t.Fatal(err)
	}
	mapping := livetv.MatchGuide("g", mappable, collect.matchChannels(nil))["1"]
	kept := 0
	for range collect.drain {
		kept++
	}
	if mapping.Match != livetv.GuideMatchNone || kept != 0 {
		t.Errorf("mapped %+v with %d of the channel's 2 programs kept; want no mapping and none published", mapping, kept)
	}
}

// TestATunerGuideIsKeyedByChannelNumber pins how a tuner's own guide, whose
// channel ids name stations, reaches channels known by their number: every
// number of a station gets its programs, wherever the document declares it.
//
//nolint:misspell // the format names a program's element "programme"
func TestATunerGuideIsKeyedByChannelNumber(t *testing.T) {
	now := utc("2026-12-07T20:00:00Z")
	program := func(id string) string {
		return `<programme start="` + now.Format("20060102150405") + `" stop="` + now.Add(time.Hour).Format("20060102150405") + `" channel="` + id + `"><title>` + id + `</title></programme>`
	}
	channel := func(id string, names ...string) string {
		return `<channel id="` + id + `"><display-name>` + strings.Join(names, "</display-name><display-name>") + "</display-name></channel>"
	}
	var mappable []livetv.MappableChannel
	for _, number := range []string{"4.1", "7", "15.1", "115.1"} {
		mappable = append(mappable, livetv.MappableChannel{ID: number, GuideID: number, Enabled: true})
	}
	for name, tc := range map[string]struct {
		body     string
		want     []string
		channels int
	}{
		"two numbers in one declaration": {channel("US1", "15.1", "KFOR", "115.1") + program("US1"), []string{"115.1 US1", "15.1 US1"}, 2},
		"declared twice, once after its program": {channel("US1", "15.1", "KFOR") + program("US1") + channel("US1", "115.1", "KFOR"),
			[]string{"115.1 US1", "15.1 US1"}, 2},
		"a program before its channel":         {program("US2") + channel("US2", "7", "WABC"), []string{"7 US2"}, 1},
		"no number":                            {channel("US3", "KNBC", "4.1 KNBC", "4.") + program("US3"), nil, 0},
		"one number of two stations":           {channel("US4", "4.1") + channel("US5", "4.1") + program("US5") + program("US4"), []string{"4.1 US4"}, 1},
		"a number the lineup does not have on": {channel("US6", "99.1", "7") + program("US6"), []string{"7 US6"}, 2},
	} {
		collect := newCollector(livetv.GuideSource{ID: "g"}, mappable, now)
		numbers := newTunerNumbers(collect)
		if _, _, err := (&Parser{}).ParseCounted(t.Context(), strings.NewReader(`<?xml version="1.0"?><tv>`+tc.body+`</tv>`), numbers); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		channels, err := numbers.finish()
		if err != nil || channels != tc.channels {
			t.Errorf("%s: %d channels, %v; want %d", name, channels, err, tc.channels)
		}
		var kept []string
		for p := range collect.drain {
			kept = append(kept, p.ChannelKey+" "+p.Title)
		}
		slices.Sort(kept)
		if !slices.Equal(kept, tc.want) {
			t.Errorf("%s: kept %q, want %q", name, kept, tc.want)
		}
	}
}
