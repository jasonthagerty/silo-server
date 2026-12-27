package epg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
)

// TestOpenerReadsTheImportDirectoryOnly pins the file location: a file in
// the import directory is read, and a path that leaves it, a missing file
// and a server with no directory all fail alike.
func TestOpenerReadsTheImportDirectoryOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.xml"), []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.xml")
	if err := os.WriteFile(outside, []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.xml")); err != nil {
		t.Fatal(err)
	}
	opener := &Opener{ImportDir: dir}
	body, err := opener.Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = body.Close()
	for name, open := range map[string]func() error{
		"a parent path":       func() error { _, err := opener.Open(t.Context(), fileConfig("../guide.xml")); return err },
		"a link out":          func() error { _, err := opener.Open(t.Context(), fileConfig("link.xml")); return err },
		"a missing file":      func() error { _, err := opener.Open(t.Context(), fileConfig("none.xml")); return err },
		"no import directory": func() error { _, err := (&Opener{}).Open(t.Context(), fileConfig("guide.xml")); return err },
	} {
		if err := open(); !errors.Is(err, livetv.ErrImportFile) || FailureCode(err) != livetv.FailureFileNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func fileConfig(path string) livetv.GuideSourceConfig {
	return livetv.GuideSourceConfig{Location: livetv.Location{File: path}}
}

// A server can gzip the HTTP response even when the file is already gzip.
func TestFetchGzippedXMLTVWithHTTPGzip(t *testing.T) {
	doc := guideDoc(utc("2026-12-08T00:00:00Z"), "+0000", map[string][]string{"a": {"News"}})
	body := gzipped(t, gzipped(t, doc))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	cfg := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/guide.xml.gz")}}
	r, err := (&Opener{}).Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	out := &sink{}
	if _, _, err := (&Parser{}).ParseCounted(t.Context(), r, out); err != nil {
		t.Fatal(err)
	}
	if got := out.program(t, "a now").ChannelKey; got != "a" {
		t.Errorf("program channel = %q, want a", got)
	}
}

// TestOpenerFetchesWithoutTellingTheAddress pins the address location,
// through the guarded client: a fetch sends the source's headers to its
// host and to no other, each refusal maps to its code, a body that stops
// sending is given up, a loopback server the test did not allow is refused,
// and no error carries any part of the address.
func TestOpenerFetchesWithoutTellingTheAddress(t *testing.T) {
	const credential = "account-7-secret"
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != "" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		_, _ = io.WriteString(w, "<tv/>")
	}))
	t.Cleanup(elsewhere.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + credential + "/moved":
			http.Redirect(w, r, elsewhere.URL+"/guide.xml", http.StatusFound)
		case "/" + credential + "/guide.xml":
			if r.Header.Get("X-Token") != "t-9" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, "<tv/>")
		case "/" + credential + "/denied":
			w.WriteHeader(http.StatusForbidden)
		case "/" + credential + "/stall":
			_, _ = io.WriteString(w, "<tv>")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	address := func(path string) livetv.GuideSourceConfig {
		return livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/" + credential + path)},
			Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("t-9")}}
	}
	livetvtest.AllowServers(t, server, elsewhere)
	plain := &Opener{StallTimeout: 50 * time.Millisecond}
	body, err := plain.Open(t.Context(), address("/guide.xml"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if text, _ := io.ReadAll(body); string(text) != "<tv/>" {
		t.Errorf("body = %q", text)
	}
	_ = body.Close()

	check := func(name string, err error, code string) {
		t.Helper()
		if FailureCode(err) != code {
			t.Errorf("%s: %v gives %s, want %s", name, err, FailureCode(err), code)
		}
		if err != nil && (strings.Contains(err.Error(), credential) || strings.Contains(err.Error(), "127.0.0.1")) {
			t.Errorf("%s: the error tells the address: %v", name, err)
		}
	}
	// A redirect to another host gets none of the source's headers.
	body, err = plain.Open(t.Context(), address("/moved"))
	if err != nil {
		t.Fatalf("a redirect elsewhere: %v; want it followed without the header", err)
	}
	_ = body.Close()
	_, err = plain.Open(t.Context(), address("/denied"))
	check("a refusal", err, livetv.FailureDenied)
	_, err = plain.Open(t.Context(), address("/gone"))
	check("a server error", err, livetv.FailureUnreachable)
	body, err = plain.Open(t.Context(), address("/stall"))
	if err != nil {
		t.Fatalf("open the stalling body: %v", err)
	}
	_, _, err = (&Parser{}).ParseCounted(context.Background(), body, &sink{})
	_ = body.Close()
	check("a body that stops sending", err, livetv.FailureUnreachable)
	unallowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<tv/>") }))
	t.Cleanup(unallowed.Close)
	_, err = plain.Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(unallowed.URL + "/" + credential)}})
	check("a loopback server the test did not allow", err, livetv.FailureBlockedAddress)
	_, err = (&Opener{}).Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("ftp://guide.example.test/" + credential)}})
	check("another scheme", err, livetv.FailureBlockedAddress)
}

// A guide fetch names the server unless the source's headers name a client.
func TestOpenerNamesTheServer(t *testing.T) {
	var agent atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent.Store(r.Header.Get("User-Agent"))
		_, _ = io.WriteString(w, "<tv/>")
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	for _, named := range []string{"", "Guide-Reader/1"} {
		config := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/guide.xml")}, Headers: map[string]livetv.Secret{}}
		want := buildinfo.UserAgent()
		if named != "" {
			config.Headers["User-Agent"], want = livetv.NewSecret(named), named
		}
		body, err := (&Opener{}).Open(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		_ = body.Close()
		if got, _ := agent.Load().(string); got != want {
			t.Errorf("asked by %q, want %q", got, want)
		}
	}
}

// TestATunerGuideIsReadWithTheTunersCurrentKey pins that each download of a
// tuner's own guide asks the tuner for its key again, and that no failure
// tells the key.
func TestATunerGuideIsReadWithTheTunersCurrentKey(t *testing.T) {
	const credential = "auth+secret/"
	var asked []string
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("DeviceAuth"))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<tv/>")
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	reads := 0
	var tunerFails error
	opener := &Opener{TunerGuideURL: server.URL + "/api/xmltv", TunerAuth: func(_ context.Context, id string) (livetv.Secret, error) {
		reads++
		return livetv.NewSecret(credential + id + strconv.Itoa(reads)), tunerFails
	}}
	config := livetv.GuideSourceConfig{TunerSourceID: "tuner-1"}
	for range 2 {
		body, err := opener.Open(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		_ = body.Close()
	}
	if want := []string{credential + "tuner-11", credential + "tuner-12"}; !slices.Equal(asked, want) {
		t.Errorf("asked with %q; want the key read for each download, %q", asked, want)
	}
	fails := func(name, code string) {
		t.Helper()
		_, err := opener.Open(t.Context(), config)
		if err == nil || FailureCode(err) != code || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v; want %s without the key", name, err, code)
		}
	}
	status = http.StatusForbidden
	fails("a refused key", livetv.FailureDenied)
	server.Close()
	fails("a service that is gone", livetv.FailureUnreachable)
	tunerFails = livetv.ErrNotFound
	fails("a deleted tuner", livetv.FailureUnreachable)
	tunerFails = livetv.ErrUnsupportedSource
	fails("a tuner without a key", livetv.FailureDenied)
}

// TestATunerGuideIsCheckedAsItIsRefreshed pins that a check refuses a guide no
// refresh could use and keeps nothing of it, that one that passed answers the
// checks after it for as long as the tuner has its key, and that its document
// serves one refresh of that tuner alone.
func TestATunerGuideIsCheckedAsItIsRefreshed(t *testing.T) {
	hour := time.Now().Truncate(time.Hour)
	numbered := map[string][]string{"US1.example": {"5.1", "WAAA"}, "US2.example": {"7", "WBBB"}}
	good := guideDoc(hour, "+0000", numbered)
	var downloads atomic.Int32
	status, document := http.StatusOK, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, document)
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	opener := &Opener{TunerGuideURL: server.URL, TunerAuth: func(_ context.Context, id string) (livetv.Secret, error) {
		return livetv.NewSecret("secret of " + id), nil
	}}
	lineup := []livetv.LineupChannel{{Key: "5.1"}, {Key: "7"}, {Key: "9.1"}}
	check := func() (int, error) {
		return opener.CheckTunerGuide(t.Context(), livetv.NewSecret("secret of tuner-1"), lineup)
	}
	for name, tc := range map[string]struct {
		status         int
		document, code string
	}{
		"refused":                     {http.StatusForbidden, "", livetv.FailureDenied},
		"not XMLTV":                   {http.StatusOK, "<html><body>moved</body></html>", livetv.FailureUnsupportedFormat},
		"without channel numbers":     {http.StatusOK, guideDoc(hour, "+0000", map[string][]string{"US1.example": {"WAAA"}}), livetv.FailureNoChannels},
		"of other channels":           {http.StatusOK, guideDoc(hour, "+0000", map[string][]string{"US3.example": {"4.1"}}), livetv.FailureNoChannels},
		"of programs that have ended": {http.StatusOK, guideDoc(hour.Add(-12*time.Hour), "+0000", numbered), livetv.FailureNoChannels},
	} {
		status, document = tc.status, tc.document
		if matched, err := check(); err == nil || matched != 0 || FailureCode(err) != tc.code || strings.Contains(err.Error(), "secret") {
			t.Errorf("a guide %s: %d matched, %v; want %s without the key", name, matched, err, tc.code)
		}
		if opener.kept != nil {
			t.Errorf("a guide %s was kept", name)
		}
	}

	status, document = http.StatusOK, good
	downloads.Store(0)
	var checks sync.WaitGroup
	for range 3 {
		checks.Go(func() {
			if matched, err := check(); err != nil || matched != 2 {
				t.Errorf("a guide with two of the tuner's three channels: %d, %v", matched, err)
			}
		})
	}
	checks.Wait()
	refresh := func(tuner string) string {
		t.Helper()
		body, err := opener.Open(t.Context(), livetv.GuideSourceConfig{TunerSourceID: tuner})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = body.Close() }()
		read, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(read)
	}
	document = "newer"
	for i, step := range []struct {
		tuner, read string
		downloads   int32
	}{{"tuner-2", "newer", 2}, {"tuner-1", good, 2}, {"tuner-1", "newer", 3}} {
		if read := refresh(step.tuner); read != step.read || downloads.Load() != step.downloads {
			t.Errorf("refresh %d, of %s, read %.20q after %d downloads; want %.20q after %d", i, step.tuner, read, downloads.Load(), step.read, step.downloads)
		}
	}

	document = good
	unlisted := []livetv.LineupChannel{{Key: "9.1"}}
	rescanned := append(slices.Clone(lineup), livetv.LineupChannel{Key: "11.1"})
	for i, step := range []struct {
		key       string
		age       time.Duration
		lineup    []livetv.LineupChannel
		matched   int
		downloads int32
	}{
		{"secret of tuner-1", 0, lineup, 2, 3},
		{"secret of tuner-1", 0, unlisted, 0, 3},
		{"tuner-1's next key", 0, lineup, 2, 4},
		{"secret of tuner-1", livetv.MinTunerGuideRefresh, lineup, 2, 5},
		{"secret of tuner-1", 0, rescanned, 2, 6},
		{"secret of tuner-1", 0, rescanned, 2, 6},
	} {
		for _, guide := range opener.kept {
			guide.at = guide.at.Add(-step.age)
		}
		matched, err := opener.CheckTunerGuide(t.Context(), livetv.NewSecret(step.key), step.lineup)
		if matched != step.matched || (matched == 0) != (err != nil && FailureCode(err) == livetv.FailureNoChannels) || downloads.Load() != step.downloads {
			t.Errorf("check %d after the document is gone: %d matched, %v after %d downloads; want %d after %d", i, matched, err, downloads.Load(), step.matched, step.downloads)
		}
	}
}

// TestACheckedTunerGuideIsKeptForMinutes pins that a refresh hours after a
// check does not read the document of then.
func TestACheckedTunerGuideIsKeptForMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opener, guide := &Opener{}, &keptGuide{at: time.Now(), document: []byte("<tv/>")}
		opener.keepGuide(guide)
		kept := func() bool {
			opener.mu.Lock()
			defer opener.mu.Unlock()
			return guide.document != nil
		}
		time.Sleep(keptGuideFor - time.Second) //nolint:forbidigo // the bubble's clock
		if !kept() {
			t.Error("gone before its time")
		}
		time.Sleep(time.Second) //nolint:forbidigo // the bubble's clock
		synctest.Wait()
		if kept() {
			t.Error("still kept after its time")
		}
	})
}

// TestKeptTunerGuidesAreBounded pins how much memory the documents kept take.
func TestKeptTunerGuidesAreBounded(t *testing.T) {
	opener := &Opener{}
	large := &keptGuide{at: time.Now(), document: make([]byte, maxKeptGuideBytes+1)}
	opener.keepGuide(large)
	if large.document != nil {
		t.Error("a document past the bound was kept")
	}
	first := &keptGuide{at: time.Now(), document: []byte("<tv/>")}
	opener.keepGuide(first)
	for range maxKeptGuides {
		opener.keepGuide(&keptGuide{at: time.Now(), document: []byte("<tv/>")})
	}
	if len(opener.kept) != maxKeptGuides || first.document != nil {
		t.Errorf("%d checks are remembered, and the document of one forgotten is kept: %t; want %d and false", len(opener.kept), first.document != nil, maxKeptGuides)
	}
}
