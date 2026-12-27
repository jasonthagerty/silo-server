package epg

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// DefaultStallTimeout is how long a fetched document may send nothing
// before its read is given up. MaxGuideParseTime bounds the whole read.
const DefaultStallTimeout = time.Minute

// errStalled is a fetched document that stopped sending.
var errStalled = errors.New("epg: guide document stopped sending")

// tunerGuideURL is where SiliconDust serves the guide of the channels one
// HDHomeRun tuner receives, named by the tuner's DeviceAuth.
const tunerGuideURL = "https://api.hdhomerun.com/api/xmltv"

// Opener reads a guide source's document: fetched through the source's
// guarded client, or opened from the TV import directory. It is the only
// code of this package that connects anywhere, and it writes no address
// rule of its own (livetv.AddressPolicy, livetv.OpenImportFile).
type Opener struct {
	// ImportDir is SILO_TV_IMPORT_DIR; empty when the server has none, and
	// then every file location answers livetv.ErrImportFile.
	ImportDir string
	// TunerAuth reads a tuner source's DeviceAuth from the tuner. The key
	// changes every few hours, so it is read for each document and kept
	// nowhere. Without it no tuner guide can be read.
	TunerAuth func(ctx context.Context, tunerSourceID string) (livetv.Secret, error)
	// TunerGuideURL is tunerGuideURL when empty; tests set their own.
	TunerGuideURL string
	// StallTimeout is DefaultStallTimeout when zero.
	StallTimeout time.Duration

	// checking lets one CheckTunerGuide run at a time, and kept, under mu, is
	// what those that passed found.
	checking sync.Mutex
	mu       sync.Mutex
	kept     []*keptGuide
}

// Open starts reading the document cfg names. The caller closes what it
// returns. An error is one of the contract's: livetv.ErrImportFile,
// livetv.ErrBlockedAddress, livetv.ErrUpstreamDenied or
// livetv.ErrUpstreamUnavailable, none carrying the address.
func (o *Opener) Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	location := cfg.Location
	switch {
	case cfg.TunerSourceID != "":
		return o.openTunerGuide(ctx, cfg.TunerSourceID)
	case location.File != "" && location.URL.IsZero():
		file, err := livetv.OpenImportFile(ctx, o.ImportDir, location.File)
		if err != nil {
			return nil, err
		}
		return file, nil
	case location.File == "" && !location.URL.IsZero():
		return o.fetch(ctx, cfg)
	}
	return nil, livetv.ErrImportFile
}

// openTunerGuide starts reading a tuner's own guide with the key the tuner
// has now, or the document a check downloaded with that key and kept.
func (o *Opener) openTunerGuide(ctx context.Context, tunerSourceID string) (io.ReadCloser, error) {
	if o.TunerAuth == nil {
		return nil, livetv.ErrUpstreamUnavailable
	}
	auth, err := o.TunerAuth(ctx, tunerSourceID)
	switch {
	case errors.Is(err, livetv.ErrUnsupportedSource):
		// The tuner answered, and is no HDHomeRun or gave no key.
		return nil, livetv.ErrUpstreamDenied
	case errors.Is(err, livetv.ErrBlockedAddress):
		return nil, err
	case err != nil:
		// No code of the tuner's answer may read as one of the guide's: no
		// guide was asked for, and it is tried again soon.
		return nil, livetv.ErrUpstreamUnavailable
	}
	if document := o.takeTunerGuide(auth); document != nil {
		return io.NopCloser(bytes.NewReader(document)), nil
	}
	return o.fetchTunerGuide(ctx, auth)
}

// fetchTunerGuide starts the download of the guide of the tuner with the key
// auth. It is fetched from a public address like any other; only the key's
// read may reach the tuner on a private network.
func (o *Opener) fetchTunerGuide(ctx context.Context, auth livetv.Secret) (io.ReadCloser, error) {
	address := o.TunerGuideURL
	if address == "" {
		address = tunerGuideURL
	}
	return o.fetch(ctx, livetv.GuideSourceConfig{Location: livetv.Location{
		URL: livetv.NewSecret(address + "?DeviceAuth=" + url.QueryEscape(auth.Reveal()))}})
}

func (o *Opener) fetch(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	address, err := url.Parse(cfg.Location.URL.Reveal())
	if err != nil {
		return nil, livetv.ErrBlockedAddress
	}
	if err := livetv.CheckURL(address); err != nil {
		return nil, err
	}
	// GuardedClient keeps the source's headers on the host they were
	// entered for: a redirect elsewhere carries none of them.
	client := livetv.GuardedClient(livetv.AddressPolicy{AllowPrivate: cfg.AllowPrivate}.ForSource(address), livetv.MaxGuideParseTime)
	ctx, cancel := context.WithCancelCause(ctx)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		cancel(nil)
		return nil, livetv.ErrBlockedAddress
	}
	for name, value := range cfg.Headers {
		request.Header.Set(name, value.Reveal())
	}
	// Asked for explicitly, the transport hands the compressed body over as
	// it is, and the parser counts it compressed and expanded.
	request.Header.Set("Accept-Encoding", "gzip")
	request.Header.Set("Accept", "application/xml, text/xml, */*")
	response, err := client.Do(request)
	if err != nil {
		cancel(nil)
		return nil, livetv.RequestFailure(err)
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		_ = response.Body.Close()
		cancel(nil)
		return nil, livetv.ErrUpstreamDenied
	case response.StatusCode < 200 || response.StatusCode > 299:
		_ = response.Body.Close()
		cancel(nil)
		return nil, livetv.ErrUpstreamUnavailable
	}
	stall := o.StallTimeout
	if stall <= 0 {
		stall = DefaultStallTimeout
	}
	return newStallReader(response.Body, stall, cancel), nil
}

// stallReader ends a body that sends nothing for the stall timeout, by
// canceling the request it belongs to.
type stallReader struct {
	body   io.ReadCloser
	cancel context.CancelCauseFunc
	timer  *time.Timer
	stall  time.Duration
	once   sync.Once
	// closed keeps a read that returns after Close, on the reader pump's
	// goroutine, from arming the timer again.
	closed atomic.Bool
}

func newStallReader(body io.ReadCloser, stall time.Duration, cancel context.CancelCauseFunc) *stallReader {
	s := &stallReader{body: body, cancel: cancel, stall: stall}
	s.timer = time.AfterFunc(stall, func() { cancel(errStalled) })
	return s
}

func (s *stallReader) Read(b []byte) (int, error) {
	n, err := s.body.Read(b)
	if n > 0 && !s.closed.Load() {
		s.timer.Reset(s.stall)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		// The transport's error names the address: none of it is kept.
		err = livetv.ErrUpstreamUnavailable
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.once.Do(func() {
		s.closed.Store(true)
		s.timer.Stop()
		s.cancel(nil)
	})
	return s.body.Close()
}

// FailureCode is the refresh failure code an administrator is shown for an
// error of opening or parsing a document. No error's text is kept.
func FailureCode(err error) string {
	if refusal, ok := errors.AsType[*RefusedError](err); ok {
		return refusal.Code()
	}
	if failure, ok := errors.AsType[*livetv.RefreshError](err); ok {
		return failure.Code
	}
	switch {
	case errors.Is(err, livetv.ErrImportFile):
		return livetv.FailureFileNotFound
	case errors.Is(err, livetv.ErrBlockedAddress):
		return livetv.FailureBlockedAddress
	case errors.Is(err, livetv.ErrUpstreamDenied):
		return livetv.FailureDenied
	}
	return livetv.FailureUnreachable
}
