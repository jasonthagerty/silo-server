package epg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// SiliconDust asks for few downloads, so what a check that passed found is
// remembered for as long as the tuner has the same key, which it changes about
// every eight hours. A check is followed by the guide's first refresh: the
// document is kept for keptGuideFor, for one refresh.
const (
	keptGuideFor  = 10 * time.Minute
	maxKeptGuides = 4
	// maxKeptGuideBytes bounds one document kept, compressed as it came. A
	// larger one is downloaded again.
	maxKeptGuideBytes = 8 << 20
)

// keptGuide is what a check that passed found, under the hash of the
// DeviceAuth it downloaded the guide with.
type keptGuide struct {
	key [sha256.Size]byte
	at  time.Time
	// lineup holds the numbers of the tuner's channels then, and listed those
	// the guide had a program for that had not ended.
	lineup, listed map[string]bool
	// document is nil once a refresh took it or keptGuideFor passed.
	document []byte
}

// CheckTunerGuide reads the guide of the tuner with the key auth as a refresh
// does, and answers for how many channels of its lineup the guide has a
// program that has not ended. None is livetv.FailureNoChannels. A guide that
// passed is not downloaded again for a check with the same key, unless the
// lineup has a channel it did not have then: SiliconDust lists what the tuner
// found in its last scan.
//
// One check runs at a time. The wait for another is bounded by that one's ctx.
func (o *Opener) CheckTunerGuide(ctx context.Context, auth livetv.Secret, lineup []livetv.LineupChannel) (int, error) {
	o.checking.Lock()
	defer o.checking.Unlock()
	o.mu.Lock()
	guide := o.keptGuide(guideKey(auth))
	if guide != nil && slices.ContainsFunc(lineup, func(channel livetv.LineupChannel) bool { return !guide.lineup[channel.Key] }) {
		guide.document = nil
		o.kept = slices.DeleteFunc(o.kept, func(kept *keptGuide) bool { return kept == guide })
		guide = nil
	}
	o.mu.Unlock()
	known := guide != nil
	if !known {
		download, err := o.fetchTunerGuide(ctx, auth)
		if err != nil {
			return 0, err
		}
		document, err := io.ReadAll(io.LimitReader(download, tunerGuideLimits.CompressedBytes+1))
		_ = download.Close()
		if err != nil {
			return 0, err
		}
		now := time.Now()
		found := newCollector(livetv.GuideSource{}, nil, now)
		if _, _, err := readTunerGuide(ctx, bytes.NewReader(document), found); err != nil {
			return 0, err
		}
		guide = &keptGuide{key: guideKey(auth), at: now, lineup: make(map[string]bool, len(lineup)), listed: found.ahead, document: document}
		for _, channel := range lineup {
			guide.lineup[channel.Key] = true
		}
	}
	matched := 0
	for _, channel := range lineup {
		if guide.listed[channel.Key] {
			matched++
		}
	}
	if matched == 0 {
		return 0, &livetv.RefreshError{Code: livetv.FailureNoChannels}
	}
	if !known {
		o.keepGuide(guide)
	}
	return matched, nil
}

func guideKey(auth livetv.Secret) [sha256.Size]byte { return sha256.Sum256([]byte(auth.Reveal())) }

func (o *Opener) keepGuide(guide *keptGuide) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.kept) == maxKeptGuides {
		// Its timer still holds it.
		o.kept[0].document = nil
		o.kept = slices.Delete(o.kept, 0, 1)
	}
	if len(guide.document) > maxKeptGuideBytes {
		guide.document = nil
	}
	o.kept = append(o.kept, guide)
	time.AfterFunc(keptGuideFor, func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		guide.document = nil
	})
}

// keptGuide answers what is remembered under key, or nil. The caller holds mu.
func (o *Opener) keptGuide(key [sha256.Size]byte) *keptGuide {
	o.kept = slices.DeleteFunc(o.kept, func(guide *keptGuide) bool {
		return time.Since(guide.at) >= livetv.MinTunerGuideRefresh
	})
	if i := slices.IndexFunc(o.kept, func(guide *keptGuide) bool { return guide.key == key }); i >= 0 {
		return o.kept[i]
	}
	return nil
}

// takeTunerGuide answers the document kept for the key auth, or nil. It is
// refreshed from once: another refresh downloads.
func (o *Opener) takeTunerGuide(auth livetv.Secret) []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	guide := o.keptGuide(guideKey(auth))
	if guide == nil {
		return nil
	}
	document := guide.document
	guide.document = nil
	return document
}
