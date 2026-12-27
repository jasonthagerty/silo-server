package epg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tunerDocument answers every tuner guide with doc, or err, and counts the
// downloads. With hold set, one waits there until it is let go.
type tunerDocument struct {
	doc       string
	err       error
	downloads atomic.Int32
	hold      chan struct{}
	// held is told of each download that comes to hold.
	held chan struct{}
	// cut ends each transfer halfway.
	cut bool
}

// holdDownloads makes every download wait until hold is closed.
func (d *tunerDocument) holdDownloads() { d.hold, d.held = make(chan struct{}), make(chan struct{}, 2) }

// waitForDownload waits until one more download is held.
func (d *tunerDocument) waitForDownload(t *testing.T) {
	t.Helper()
	select {
	case <-d.held:
	case <-time.After(10 * time.Second):
		t.Fatal("no download began")
	}
}

func (d *tunerDocument) Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	if cfg.TunerSourceID == "" {
		return nil, livetv.ErrImportFile
	}
	d.downloads.Add(1)
	if d.hold != nil {
		select {
		case d.held <- struct{}{}:
		default:
		}
		select {
		case <-d.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if d.err != nil {
		return nil, d.err
	}
	if d.cut {
		return io.NopCloser(io.MultiReader(strings.NewReader(d.doc[:len(d.doc)/2]), iotest.ErrReader(io.ErrUnexpectedEOF))), nil
	}
	return io.NopCloser(strings.NewReader(d.doc)), nil
}

// tunerGuideFixture is a tuner "a" with its own guide, whose document is
// testdata/tuner_guide.xml: two hours of 5.1, 7, and one station on 15.1 and
// 115.1.
type tunerGuideFixture struct {
	*guideFixture
	document *tunerDocument
	guide    livetv.GuideSource
}

func newTunerGuideFixture(t *testing.T) *tunerGuideFixture {
	t.Helper()
	doc, err := os.ReadFile("testdata/tuner_guide.xml")
	if err != nil {
		t.Fatal(err)
	}
	f := &tunerGuideFixture{guideFixture: newGuideFixture(t), document: &tunerDocument{doc: string(doc)}}
	f.now = utc("2026-12-07T20:20:00Z")
	f.tuner("a")
	f.guide = f.ownGuide("a")
	return f
}

func (f *tunerGuideFixture) tuner(name string) {
	f.t.Helper()
	id := f.prefix + name
	f.exec(`INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'tuner', $1, true)`, id)
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, id) })
}

func (f *tunerGuideFixture) ownGuide(tuner string) livetv.GuideSource {
	f.t.Helper()
	name, on := f.prefix+"guide of "+tuner, true
	guide, err := f.store.CreateGuideSource(context.Background(), livetv.GuideSourceEdit{Name: &name, Enabled: &on,
		Config: &livetv.GuideSourceConfig{TunerSourceID: f.prefix + tuner}})
	if err != nil {
		f.t.Fatal(err)
	}
	return guide
}

// numbered adds a channel of a source with its number as guide id.
func (f *tunerGuideFixture) numbered(source, number string, on bool) string {
	f.t.Helper()
	id := f.prefix + source + " " + number
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_id, enabled) VALUES ($1, $2, $1, $3, $4, $5)`,
		id, f.prefix+source, "Channel "+number, number, on)
	return id
}

func (f *tunerGuideFixture) tunerRefresher() *Refresher {
	return &Refresher{Store: f.store, Publisher: f.publisher, Parser: &Parser{}, Reader: f.document, Now: func() time.Time { return f.now }}
}

func (f *tunerGuideFixture) refreshGuide(id string) {
	f.t.Helper()
	if _, err := f.tunerRefresher().Refresh(context.Background(), id, false); err != nil {
		f.t.Fatal(err)
	}
}

func (f *tunerGuideFixture) match(channelID string) string {
	f.t.Helper()
	m := mapped(f.guideFixture, channelID)
	return strings.TrimSpace(string(m.Match) + " " + m.ChannelKey + " " + m.GuideSourceID)
}

// age puts what is stored of the tuner's guide d further back.
func (f *tunerGuideFixture) age(d time.Duration) {
	f.t.Helper()
	f.exec(`UPDATE tv_epg_sources SET last_refresh_at = last_refresh_at - make_interval(secs => $2),
		last_success_at = last_success_at - make_interval(secs => $2),
		tuner_read_at = tuner_read_at - make_interval(secs => $2) WHERE id = $1`, f.guide.ID, d.Seconds())
}

// stored is the tuner's guide as stored, and whether it is due.
func (f *tunerGuideFixture) stored() (livetv.GuideSource, bool) {
	f.t.Helper()
	source, err := f.store.GetGuideSource(context.Background(), f.guide.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	due, err := f.store.Due(context.Background(), f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return source, slices.Contains(due, f.guide.ID)
}

// TestATunerGuideMatchesItsOwnTunerDB pins whose channels a tuner's own guide
// is matched to by itself: its tuner's, by number, and no channel of another
// source with the same number, where the number is another station. One an
// earlier refresh matched is let go, and one an administrator mapped stays.
func TestATunerGuideMatchesItsOwnTunerDB(t *testing.T) {
	f := newTunerGuideFixture(t)
	ctx := context.Background()
	f.tuner("b")
	guideB := f.ownGuide("b")
	mine, second, theirs := f.numbered("a", "5.1", true), f.numbered("a", "115.1", true), f.numbered("b", "5.1", true)
	seven, byName, byHand := f.numbered("source", "7", true), f.channel("WBBB", ""), f.channel("By hand", "")
	wrong := f.numbered("source", "15.1", true)
	f.exec(`UPDATE tv_channels SET guide_match = 'guide_id', guide_source_id = $2, guide_channel_key = '15.1' WHERE id = $1`, wrong, f.guide.ID)
	f.exec(`UPDATE tv_channels SET guide_match = 'override', guide_source_id = $2, guide_channel_key = '7' WHERE id = $1`, byHand, f.guide.ID)

	f.refreshGuide(f.guide.ID)
	for id, want := range map[string]string{
		mine: "guide_id 5.1 " + f.guide.ID, second: "guide_id 115.1 " + f.guide.ID, byHand: "override 7 " + f.guide.ID,
		theirs: "none", seven: "none", byName: "none", wrong: "none",
	} {
		if got := f.match(id); got != want {
			t.Errorf("%s is %q, want %q", id, got, want)
		}
	}
	if got := titles(f.rows(second, f.now))["Gamma Late"].ID; got == "" {
		t.Error("the second number of a station has no listings")
	}
	if got := titles(f.rows(byHand, f.now))["Beta Late"].ID; got == "" {
		t.Error("a channel of another source mapped by hand has no listings")
	}
	for name, test := range map[string]struct {
		channel string
		whole   bool
		want    []string
	}{
		"the other tuner's channel": {theirs, false, []string{guideB.ID}},
		"another source turned on":  {seven, true, nil},
		"mapped by hand":            {byHand, false, []string{f.guide.ID}},
	} {
		asked, err := f.store.GuideSourcesFor(ctx, []string{test.channel}, test.whole)
		asked = slices.DeleteFunc(asked, func(id string) bool { return id != f.guide.ID && id != guideB.ID })
		if err != nil || !slices.Equal(asked, test.want) {
			t.Errorf("%s asks %v, %v; want %v", name, asked, err, test.want)
		}
	}
	f.refreshGuide(guideB.ID)
	if got := f.match(theirs); got != "guide_id 5.1 "+guideB.ID {
		t.Errorf("the other tuner's channel after its own guide = %q", got)
	}
}

// TestATunerGuideFillsChannelsThatAreOffDB pins that a tuner's own guide
// stores the listings of its tuner's channels that are off, so one turned on
// shows them with no download; that viewers see and are told nothing of a
// channel while it is off, and an administrator is told what the ones that are
// on got.
func TestATunerGuideFillsChannelsThatAreOffDB(t *testing.T) {
	f := newTunerGuideFixture(t)
	ctx := context.Background()
	on, off := f.numbered("a", "5.1", true), f.numbered("a", "7", false)
	published, err := f.tunerRefresher().Refresh(ctx, f.guide.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if published.Channels != 1 || published.Programs != len(f.rows(on, f.now)) {
		t.Errorf("published %d programs across %d channels; want those of the channel that is on", published.Programs, published.Channels)
	}
	if got := titles(f.rows(off, f.now)); got["Beta Evening"].ID == "" || got["Beta Late"].ID == "" {
		t.Fatalf("the channel that is off has %v; want its two programs", got)
	}
	told := slices.Concat(f.changed...)
	if !slices.Contains(told, on) || slices.Contains(told, off) {
		t.Errorf("viewers were told of %v; want the channel that is on alone", told)
	}
	source, _ := f.store.GetGuideSource(ctx, f.guide.ID)
	if source.ChannelsGained == nil || *source.ChannelsGained != 1 {
		t.Errorf("gained %v channels; want the one viewers have", source.ChannelsGained)
	}

	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	repo := tv.NewRepository(f.pool)
	var user int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, f.prefix+"viewer").Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })
	f.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, f.prefix+"profile", user)
	collection, err := repo.CreateCollection(ctx, tv.Collection{Name: f.prefix + "live", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{on, off}); err != nil {
		t.Fatal(err)
	}
	scope, projector := access.Scope{UserID: user, ProfileID: f.prefix + "profile"}, tv.NewProjector(repo)
	seen := func() string {
		t.Helper()
		onNow, err := projector.OnNow(ctx, scope, tv.OnNowQuery{ChannelQuery: tv.ChannelQuery{CollectionID: collection.ID}, Limit: 10, At: f.now})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range onNow.Rows {
			if row.Now.Program != nil {
				out = append(out, row.Now.Program.Title)
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	if got := seen(); got != "Alpha Evening" {
		t.Errorf("with the channel off a viewer sees %q", got)
	}
	f.exec(`UPDATE tv_channels SET enabled = true WHERE id = $1`, off)
	if got := seen(); got != "Alpha Evening, Beta Evening" {
		t.Errorf("turned on, with no other refresh, a viewer sees %q", got)
	}
}

// TestATunerGuideIsReadOnceByItselfDB pins that the server alone downloads a
// tuner's own guide once in 20 hours, whoever asks and on whichever server: of
// refreshes of its own that all find it readable one downloads, and a document
// that could not be used counts. An administrator's refresh always reads, beside
// another and when that one began first.
func TestATunerGuideIsReadOnceByItselfDB(t *testing.T) {
	f := newTunerGuideFixture(t)
	ctx := t.Context()
	f.now = time.Now().UTC()
	hour := f.now.Truncate(time.Hour)
	f.document.doc = guideDoc(hour, "+0000", map[string][]string{"US1.example": {"5.1", "WAAA"}})
	f.numbered("a", "5.1", true)
	f.document.holdDownloads()
	byItself := func(ctx context.Context) error {
		// Each time on another server.
		_, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID)
		return err
	}
	// at is a refresher that calls reached once it has read the source.
	at := func(reached func()) *Refresher {
		refresher, once := f.tunerRefresher(), sync.OnceFunc(reached)
		refresher.Now = func() time.Time { once(); return f.now }
		return refresher
	}
	const servers = 8
	var looked sync.WaitGroup
	looked.Add(servers + 1)
	ended, asked, begun := make(chan error, servers), make(chan error, 1), make(chan struct{})
	for range servers {
		go func() {
			_, err := at(func() { looked.Done(); looked.Wait() }).RefreshByItself(ctx, f.guide.ID)
			ended <- err
		}()
	}
	go func() {
		_, err := at(func() { looked.Done(); <-begun }).Refresh(ctx, f.guide.ID, false)
		asked <- err
	}()
	f.document.waitForDownload(t)
	for range servers - 1 {
		select {
		case err := <-ended:
			if !errors.Is(err, livetv.ErrGuideNotDue) {
				t.Errorf("a refresh beside the first: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d downloads at once; want one", f.document.downloads.Load())
		}
	}
	close(begun)
	f.document.waitForDownload(t) // the administrator's
	close(f.document.hold)
	if err := errors.Join(<-ended, <-asked); err != nil {
		t.Fatal(err)
	}
	if n := f.document.downloads.Load(); n != 2 {
		t.Errorf("%d downloads; want the server's and the administrator's", n)
	}

	step := func(name string, want bool) {
		t.Helper()
		before := f.document.downloads.Load()
		source, err := f.store.GetGuideSource(ctx, f.guide.ID)
		if err != nil {
			t.Fatal(err)
		}
		err = byItself(ctx)
		if read := f.document.downloads.Load() > before; read != want || !want && !errors.Is(err, livetv.ErrGuideNotDue) {
			t.Errorf("%s: read %t, %v; want %t", name, read, err, want)
		}
		if retry := source.RetryAt(); retry != nil && !want && !retry.After(f.now) {
			t.Errorf("%s: the next try is said to be at %v", name, retry)
		}
	}
	step("at once after a success", false)
	f.age(19*time.Hour + 55*time.Minute)
	step("just under 20 hours on", false)

	// No document, 5 minutes on: only the last one holds it back.
	f.document.err = livetv.ErrUpstreamUnavailable
	_, _ = f.tunerRefresher().Refresh(ctx, f.guide.ID, false)
	f.now = f.now.Add(6 * time.Minute)
	step("a failure, 20 hours after the last document", true)
	step("at once after a failure with no document", false)
	f.now = f.now.Add(16 * time.Minute)
	step("the second retry", true)

	// A document past the bounds came all the same.
	var many strings.Builder
	many.WriteString("<tv>")
	for i := range tunerGuideLimits.Channels + 1 {
		fmt.Fprintf(&many, `<channel id="US%d"><display-name>%d.1</display-name></channel>`, i, i)
	}
	many.WriteString("</tv>")
	f.document.err, f.document.doc = nil, many.String()
	_, _ = f.tunerRefresher().Refresh(ctx, f.guide.ID, false)
	if source, _ := f.store.GetGuideSource(ctx, f.guide.ID); source.StatusCode != livetv.FailureTooLarge {
		t.Errorf("a document of too many channels: %s", source.StatusCode)
	}
	f.now = f.now.Add(2 * time.Hour)
	step("two hours after a document that could not be used", false)
	f.now = f.now.Add(18*time.Hour + time.Minute)
	step("20 hours after it", true)

	// The tuner deleted: nothing reads the guide, and nothing is announced.
	f.now = f.now.Add(48 * time.Hour)
	f.exec(`DELETE FROM tv_sources WHERE id = $1`, f.prefix+"a")
	step("the tuner deleted", false)
	source, _ := f.store.GetGuideSource(ctx, f.guide.ID)
	if due, err := f.store.Due(ctx, f.now); err != nil || slices.Contains(due, f.guide.ID) || source.RetryAt() != nil {
		t.Errorf("the guide of a deleted tuner: due %v, %v, tried again at %v", due, err, source.RetryAt())
	}
}

// TestAFailedRefreshForgetsNoTunerDocumentDB pins that a document that came
// keeps the server from another download for 20 hours whatever became of it,
// also after an administrator's refresh that got none.
func TestAFailedRefreshForgetsNoTunerDocumentDB(t *testing.T) {
	for name, code := range map[string]string{"held": "", "unusable": livetv.FailureNoChannels, "not published": livetv.FailureStoreFailed} {
		t.Run(name, func(t *testing.T) {
			f := newTunerGuideFixture(t)
			ctx := context.Background()
			f.now = time.Now().UTC()
			hour := f.now.Truncate(time.Hour)
			doc := func(hour time.Time) string {
				return guideDoc(hour, "+0000", map[string][]string{"US1.example": {"5.1", "WAAA"}})
			}
			channel := f.numbered("a", "5.1", true)
			switch name {
			case "held":
				f.document.doc = doc(hour)
				f.refreshGuide(f.guide.ID)
				f.age(30 * time.Hour)
				f.document.doc = doc(hour.Add(-48 * time.Hour))
			case "unusable":
				// It parses, and has lost the channel numbers.
				f.document.doc = doc(hour)
				f.refreshGuide(f.guide.ID)
				f.age(30 * time.Hour)
				f.document.doc = guideDoc(hour, "+0000", map[string][]string{"US1.example": {"WAAA"}})
			case "not published":
				f.document.doc = doc(hour)
				f.failWritesOn(channel, "xmltv")
			}
			_, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID)
			_, held := errors.AsType[*livetv.HeldError](err)
			if failure, _ := errors.AsType[*livetv.RefreshError](err); held != (code == "") || !held && (failure == nil || failure.Code != code) {
				t.Fatalf("the document's own refresh: %v", err)
			}
			if code != livetv.FailureStoreFailed && len(f.rows(channel, hour)) != 2 {
				t.Error("the guide published before is not kept")
			}

			f.age(time.Hour)
			f.document.err = livetv.ErrUpstreamUnavailable
			if _, err := f.tunerRefresher().Refresh(ctx, f.guide.ID, false); err == nil {
				t.Fatal("an administrator's refresh with the service out of reach did not fail")
			}
			downloads := f.document.downloads.Load()
			for _, wait := range []time.Duration{0, 18*time.Hour + 59*time.Minute} {
				f.age(wait)
				_, due := f.stored()
				_, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID)
				if due || !errors.Is(err, livetv.ErrGuideNotDue) || f.document.downloads.Load() != downloads {
					t.Errorf("%v after an administrator's refresh got nothing: due %t, read %v; want neither", wait, due, err)
				}
			}
			f.age(2 * time.Minute)
			if _, _ = f.tunerRefresher().RefreshByItself(ctx, f.guide.ID); f.document.downloads.Load() != downloads+1 {
				t.Error("not read 20 hours after the document")
			}
			f.age(9 * time.Hour)
			if _, due := f.stored(); !due {
				t.Error("not due 29 hours after the document")
			}
		})
	}
}

// TestATunerGuideIsClaimedBeforeItsDownloadDB pins that the server stores that
// it reads a tuner guide before it downloads it, and downloads nothing when it
// cannot; and that a refresh that got no document leaves what was stored.
func TestATunerGuideIsClaimedBeforeItsDownloadDB(t *testing.T) {
	f := newTunerGuideFixture(t)
	ctx := t.Context()
	f.now = time.Now().UTC()
	f.document.doc = guideDoc(f.now.Truncate(time.Hour), "+0000", map[string][]string{"US1.example": {"5.1", "WAAA"}})
	f.numbered("a", "5.1", true)

	name := fmt.Sprintf("epg_test_claim_%d", time.Now().UnixNano())
	f.exec(`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.id = '` + f.guide.ID + `' THEN RAISE EXCEPTION 'injected failure'; END IF; RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER ` + name + ` BEFORE UPDATE OF tuner_read_at ON tv_epg_sources FOR EACH ROW EXECUTE FUNCTION ` + name + `()`)
	drop := func() { _, _ = f.pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS `+name+`() CASCADE`) }
	t.Cleanup(drop)
	_, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID)
	if failure, _ := errors.AsType[*livetv.RefreshError](err); failure == nil || failure.Code != livetv.FailureStoreFailed || f.document.downloads.Load() != 0 {
		t.Errorf("with the database refusing: %v after %d downloads; want store_failed and none", err, f.document.downloads.Load())
	}
	drop()
	if source, _ := f.stored(); source.RetryAt() == nil || source.RetryAt().Sub(*source.LastRefreshAt) != livetv.RefreshRetry(1) {
		t.Errorf("a failure before the download is tried again at %v; want the usual retry", source.RetryAt())
	}
	f.age(livetv.RefreshRetry(1) + time.Minute)
	if _, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID); err != nil {
		t.Fatalf("the retry: %v", err)
	}

	// A server that shuts down while it downloads.
	f.age(30 * time.Hour)
	before, _ := f.stored()
	f.document.holdDownloads()
	reading, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := f.tunerRefresher().RefreshByItself(reading, f.guide.ID)
		done <- err
	}()
	f.document.waitForDownload(t)
	if during, due := f.stored(); during.TunerReadAt == nil || !during.TunerReadAt.Equal(f.now.Truncate(time.Microsecond)) || due {
		t.Errorf("during the download it is said to be read at %v, due %t; want %v", during.TunerReadAt, due, f.now)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the refresh that was stopped: %v", err)
	}
	if after, due := f.stored(); after.TunerReadAt == nil || !after.TunerReadAt.Equal(*before.TunerReadAt) || !due {
		t.Errorf("stopped, it is said to be read at %v, due %t; want %v as before", after.TunerReadAt, due, before.TunerReadAt)
	}

	f.document.hold, f.document.cut = nil, true
	if _, err := f.tunerRefresher().RefreshByItself(ctx, f.guide.ID); err == nil {
		t.Error("a transfer cut off partway did not fail")
	}
	after, _ := f.stored()
	if after.TunerReadAt == nil || !after.TunerReadAt.Equal(*before.TunerReadAt) ||
		after.RetryAt() == nil || after.RetryAt().Sub(*after.LastRefreshAt) != livetv.RefreshRetry(1) {
		t.Errorf("cut off partway, it is said to be read at %v and tried again at %v; want %v as before and the usual retry",
			after.TunerReadAt, after.RetryAt(), before.TunerReadAt)
	}
}

// TestARefreshWithNoTunerDocumentKeepsAnothersDB runs an administrator's
// refresh beside the server's: whichever gets no document, the other's counts.
func TestARefreshWithNoTunerDocumentKeepsAnothersDB(t *testing.T) {
	for name, serverGetsIt := range map[string]bool{"the server's document": true, "the administrator's document": false} {
		t.Run(name, func(t *testing.T) {
			f := newTunerGuideFixture(t)
			ctx := t.Context()
			f.now = time.Now().UTC()
			f.numbered("a", "5.1", true)
			doc := guideDoc(f.now.Truncate(time.Hour), "+0000", map[string][]string{"US1.example": {"5.1", "WAAA"}})
			// start runs one refresh up to its download, on a clock of its own.
			start := func(now time.Time, gets bool, refresh func(*Refresher) error) (finish func()) {
				document := &tunerDocument{doc: doc}
				document.holdDownloads()
				if !gets {
					document.err = livetv.ErrUpstreamUnavailable
				}
				refresher := f.tunerRefresher()
				refresher.Reader, refresher.Now = document, func() time.Time { return now }
				done := make(chan error, 1)
				go func() { done <- refresh(refresher) }()
				document.waitForDownload(t)
				return func() {
					close(document.hold)
					if err := <-done; (err == nil) != gets {
						t.Errorf("a refresh that gets its document %t: %v", gets, err)
					}
				}
			}
			later := f.now.Add(time.Second)
			server := start(f.now, serverGetsIt, func(r *Refresher) error {
				_, err := r.RefreshByItself(ctx, f.guide.ID)
				return err
			})
			administrator := start(later, !serverGetsIt, func(r *Refresher) error {
				_, err := r.Refresh(ctx, f.guide.ID, false)
				return err
			})
			administrator()
			server()
			want := later
			if serverGetsIt {
				want = f.now
			}
			if source, _ := f.stored(); source.TunerReadAt == nil || !source.TunerReadAt.Equal(want.Truncate(time.Microsecond)) {
				t.Errorf("read at %v; want %v", source.TunerReadAt, want)
			}
		})
	}
}

// TestANewAddressClearsATunerGuidesOffChannelsDB gives a tuner's guide another
// address: what it stored for channels that are off goes with it, as no refresh
// from the new address goes over them, and the new one may be read at once. The
// same tuner sent again is no new address.
func TestANewAddressClearsATunerGuidesOffChannelsDB(t *testing.T) {
	f := newTunerGuideFixture(t)
	on, off := f.numbered("a", "5.1", true), f.numbered("a", "7", false)
	f.refreshGuide(f.guide.ID)
	had, hadOff := len(f.rows(on, f.now)), len(f.rows(off, f.now))
	save := func(config livetv.GuideSourceConfig) livetv.GuideSource {
		t.Helper()
		current, _ := f.stored()
		saved, err := f.store.UpdateGuideSource(context.Background(), f.guide.ID, current.Revision, livetv.GuideSourceEdit{Config: &config})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	if same := save(livetv.GuideSourceConfig{TunerSourceID: f.prefix + "a"}); same.TunerReadAt == nil || hadOff == 0 || len(f.rows(off, f.now)) != hadOff {
		t.Errorf("the same tuner sent again: read at %v, %d programs of the channel that is off; want what there was", same.TunerReadAt, len(f.rows(off, f.now)))
	}
	if other := save(livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}); other.TunerReadAt != nil {
		t.Errorf("another address is said to be read at %v", other.TunerReadAt)
	}
	if n, nOff := len(f.rows(on, f.now)), len(f.rows(off, f.now)); n != had || nOff != 0 {
		t.Errorf("another address leaves %d programs of the channel that is on and %d of the one that is off; want %d and none", n, nOff, had)
	}
}
