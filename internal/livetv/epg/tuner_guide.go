package epg

import (
	"context"
	"io"
	"regexp"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// tunerGuideLimits bound a tuner guide's document, which is held whole while
// it is parsed (tunerNumbers). One tuner's is a few megabytes: about a
// hundred channels and some thousands of programs.
var tunerGuideLimits = Limits{CompressedBytes: 32 << 20, ExpandedBytes: 32 << 20, Channels: 2000, Programs: 100_000}

// moveTunerRead stores to as GuideSource.TunerReadAt where it still is from:
// before a download, and back when no document came. It answers ErrStale, with
// nothing stored, when another refresh stored its own meanwhile or the source
// has another address, so of refreshes that begin at once, on any server, one
// goes on.
func (s *Store) moveTunerRead(ctx context.Context, id string, generation int64, from, to *time.Time) error {
	tag, err := s.pool.Exec(ctx, `UPDATE tv_epg_sources SET tuner_read_at = $4
		WHERE id = $1 AND config_generation = $2 AND tuner_read_at IS NOT DISTINCT FROM $3`, id, generation, from, to)
	if err != nil {
		return storeError(err)
	}
	if tag.RowsAffected() == 0 {
		return livetv.ErrStale
	}
	return nil
}

// readTunerGuide parses a tuner's own guide into next by channel number
// (tunerNumbers). The channels it counts are the numbers.
func readTunerGuide(ctx context.Context, document io.Reader, next livetv.GuideSink) (livetv.GuideStats, map[SkipReason]int, error) {
	numbers := newTunerNumbers(next)
	stats, skips, err := (&Parser{Limits: tunerGuideLimits}).ParseCounted(ctx, document, numbers)
	if err == nil {
		stats.Channels, err = numbers.finish()
	}
	return stats, skips, err
}

// guideNumber is a channel's number as a tuner writes it: "5", "15.1".
var guideNumber = regexp.MustCompile(`^\d+(\.\d+)?$`)

// tunerNumbers is the sink a tuner guide is parsed into, in front of the
// collector. The guide's channel ids name stations, and a tuner's channels
// have their number as guide id, so it gives next one channel for each number
// among a station's display names, with all the station's programs. A station
// without a number is left out, and a number two stations claim is the first
// one's.
//
// A station can be declared again with another number (one station on 15.1
// and 115.1), and its programs may come before any of its declarations. So
// nothing goes to next until the document has ended (finish). What is held is
// bounded as the document is (tunerGuideLimits), and a server runs one refresh
// at a time.
type tunerNumbers struct {
	next livetv.GuideSink

	stations map[string]livetv.GuideChannel
	order    []string
	programs map[string][]livetv.GuideProgram
}

func newTunerNumbers(next livetv.GuideSink) *tunerNumbers {
	return &tunerNumbers{next: next, stations: map[string]livetv.GuideChannel{}, programs: map[string][]livetv.GuideProgram{}}
}

func (n *tunerNumbers) Channel(channel livetv.GuideChannel) error {
	if _, seen := n.stations[channel.Key]; !seen {
		n.order = append(n.order, channel.Key)
	}
	// Sent again, it has the names of every declaration.
	n.stations[channel.Key] = channel
	return nil
}

func (n *tunerNumbers) Program(program livetv.GuideProgram) error {
	n.programs[program.ChannelKey] = append(n.programs[program.ChannelKey], program)
	return nil
}

// finish gives next the channels by number and their programs, and answers
// how many channels there are.
func (n *tunerNumbers) finish() (int, error) {
	given := map[string]bool{}
	for _, station := range n.order {
		channel := n.stations[station]
		var numbers []string
		names := slices.DeleteFunc(slices.Clone(channel.DisplayNames), func(name string) bool {
			if !guideNumber.MatchString(name) {
				return false
			}
			numbers = append(numbers, name)
			return true
		})
		// Each number is one channel of the tuner, however often its station
		// was declared.
		channel.DisplayNames, channel.Declarations, channel.Declared = names, 1, nil
		for _, number := range numbers {
			if given[number] {
				continue
			}
			given[number] = true
			channel.Key = livetv.BoundKey(number)
			if err := n.next.Channel(channel); err != nil {
				return 0, err
			}
			for _, program := range n.programs[station] {
				program.ChannelKey = channel.Key
				if err := n.next.Program(program); err != nil {
					return 0, err
				}
			}
		}
		delete(n.programs, station)
	}
	return len(given), nil
}
