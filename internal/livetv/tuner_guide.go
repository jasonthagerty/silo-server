package livetv

import (
	"fmt"
	"hash/fnv"
	"time"
)

// A tuner guide is a guide source read from the guide a tuner's maker serves
// for that very tuner (GuideSourceConfig.TunerSourceID): SiliconDust's, for
// an HDHomeRun. The service asks to be read at random intervals of 20 to 28
// hours, so a tuner guide keeps longer times than another guide source.
const (
	// DefaultTunerGuideRefresh is a tuner guide's interval when none is given,
	// and MinTunerGuideRefresh the shortest it takes. The server itself never
	// reads one sooner after the last document it got (ReadableByItself).
	DefaultTunerGuideRefresh = 24 * time.Hour
	MinTunerGuideRefresh     = 20 * time.Hour
	// TunerGuideSpread is how far from its interval a tuner guide's next
	// refresh may fall, either way (GuideSource.NextRefresh).
	TunerGuideSpread = 4 * time.Hour
)

const fieldTunerSourceID = "tuner_source_id"

// ValidateGuideConfig checks where a guide is read from, as an administrator
// gives it: a tuner's own guide, which takes no address, headers or
// allow_private, or what ValidateLocation takes. Whether the tuner exists,
// the store checks.
func ValidateGuideConfig(config GuideSourceConfig) error {
	switch {
	case config.TunerSourceID == "":
		return ValidateLocation("", config.Location, config.Headers, config.AllowPrivate)
	case !config.Location.URL.IsZero() || config.Location.File != "":
		return &FieldError{Field: fieldTunerSourceID, Detail: "send url, file or tuner_source_id, one of them"}
	case len(config.Headers) > 0 || config.AllowPrivate:
		return &FieldError{Field: fieldTunerSourceID, Detail: "a tuner's own guide takes no headers and no allow_private"}
	}
	return nil
}

// NextRefresh is when the guide source, if it is on, is read again by itself
// (NextRefresh). A tuner guide's interval counts from TunerReadAt, up to
// TunerGuideSpread off it, and never ends sooner than readableFrom. The time
// follows from the stored source alone, so every server gives the same.
//
// A tuner guide whose programs a restore left out is read again even when it
// refreshes only by hand, as any other is (handlers.TVLiveGuide.due). So is one
// whose first read was lost (firstReadLost).
func (g GuideSource) NextRefresh() (at time.Time, ok bool) {
	if g.TunerSourceID == "" {
		return NextRefresh(g.Status, g.LastRefreshAt, g.Failures, g.RefreshInterval)
	}
	interval := g.RefreshInterval
	if interval <= 0 {
		if !g.Emptied() && !g.firstReadLost() {
			return time.Time{}, false
		}
		interval = DefaultTunerGuideRefresh
	}
	at = g.readableFrom()
	if read := g.TunerReadAt; read != nil {
		earliest := max(interval-TunerGuideSpread, MinTunerGuideRefresh)
		h := fnv.New64a()
		_, _ = fmt.Fprintf(h, "%s %d", g.ID, read.Unix())
		spread := time.Duration(h.Sum64() % uint64(interval+TunerGuideSpread-earliest+1)).Truncate(time.Second) //nolint:gosec // under the spread
		if planned := read.Add(earliest + spread); planned.After(at) {
			at = planned
		}
	}
	return at, true
}

// Emptied reports a guide source a restore left without the programs it had
// published (backup.PGLoader.InterruptWork), until a refresh works again.
func (g GuideSource) Emptied() bool {
	return g.PublishedGeneration > 0 && g.LastSuccessAt == nil && (g.Status == SourceNeverRefreshed || g.Status == SourceFailed)
}

// firstReadLost reports a tuner guide whose first read from its present address
// began and was never recorded, as its server was lost. One that is being read
// for the first time is the same until that read ends; ReadableByItself refuses
// both for MinTunerGuideRefresh.
func (g GuideSource) firstReadLost() bool {
	return g.TunerReadAt != nil && g.Status == SourceNeverRefreshed
}

// RetryAt is when a failing guide source is read again by itself, nil when it
// is not failing or nothing will read it: it is off, has no address, refreshes
// only when an administrator asks, or is the guide of a tuner that is idle.
func (g GuideSource) RetryAt() *time.Time {
	if g.Status != SourceFailed || g.LastRefreshAt == nil || !g.Enabled || !g.ConfigPresent || g.TunerIdle {
		return nil
	}
	at, ok := g.NextRefresh()
	if !ok {
		return nil
	}
	return &at
}

// ReadableByItself reports whether the server may read the guide source now
// without an administrator's word. Only a tuner guide is ever refused.
func (g GuideSource) ReadableByItself(now time.Time) bool {
	return g.TunerSourceID == "" || g.Enabled && !g.TunerIdle && !g.readableFrom().After(now)
}

// readableFrom is the earliest the server reads a tuner guide by itself:
// MinTunerGuideRefresh after TunerReadAt, whatever became of that document,
// and after a refresh that failed no sooner than its retry (RefreshRetry).
func (g GuideSource) readableFrom() time.Time {
	var at time.Time
	if g.TunerReadAt != nil {
		at = g.TunerReadAt.Add(MinTunerGuideRefresh)
	}
	if last := g.LastRefreshAt; last != nil && g.Status == SourceFailed {
		if retry := last.Add(RefreshRetry(g.Failures)); retry.After(at) {
			at = retry
		}
	}
	return at
}

// Serves reports whether the guide source may be matched by itself to the
// channels of a live source: a tuner guide only to its own tuner's, since
// another source's "5.1" or "7" is another station. An administrator may map
// any channel to it by hand.
func (g GuideSource) Serves(liveSourceID string) bool {
	return g.TunerSourceID == "" || g.TunerSourceID == liveSourceID
}

// Stores reports whether a refresh stores programs for a channel that is
// matched to the guide source: one that is on, and of a tuner guide every
// channel of its tuner, so that one turned on has its listings at once and
// needs no download.
func (g GuideSource) Stores(c MappableChannel) bool {
	return c.Enabled || g.TunerSourceID != "" && g.TunerSourceID == c.SourceID
}

// MarkForeign sets Foreign on the channels the guide source does not serve,
// for MatchGuide and OpenTo.
func (g GuideSource) MarkForeign(channels []MappableChannel) []MappableChannel {
	for i := range channels {
		channels[i].Foreign = !g.Serves(channels[i].SourceID)
	}
	return channels
}
