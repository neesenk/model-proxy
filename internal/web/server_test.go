package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// TestMain keeps web tests offline by default: takeover/catalog handlers that
// fall through to models.dev or pricing on a fresh temp HOME fail fast instead
// of stalling 10s against the live internet. Tests serving a mock catalog
// override MP_MODELSDEV_URL / MP_PRICING_URL via t.Setenv.
func TestMain(m *testing.M) {
	if os.Getenv("MP_MODELSDEV_URL") == "" {
		os.Setenv("MP_MODELSDEV_URL", "http://127.0.0.1:1")
	}
	if os.Getenv("MP_PRICING_URL") == "" {
		os.Setenv("MP_PRICING_URL", "http://127.0.0.1:1")
	}
	os.Exit(m.Run())
}

// permissiveAssetFS deliberately accepts every Open path. It makes the
// traversal test prove serveUI rejects before relying on an FS implementation.
type permissiveAssetFS struct{ opened []string }

func (assets *permissiveAssetFS) Open(name string) (fs.File, error) {
	assets.opened = append(assets.opened, name)
	return fstest.MapFS{"asset": {Data: []byte("SECRET")}}.Open("asset")
}

type completedLogin struct{}

func (completedLogin) Run(context.Context) LoginUpdate {
	return LoginUpdate{State: "done", Result: "account"}
}

func TestServeUITraversalGuard(t *testing.T) {
	assets := &permissiveAssetFS{}
	s, err := New(Options{Service: NewAdminService(Ports{}), Assets: assets})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	bad := httptest.NewRecorder()
	// serveUI itself must reject the traversal before touching the FS — going
	// through the mux would let ServeMux's path cleaning redirect first, which
	// is a different layer than the one this test pins.
	s.serveUI(bad, httptest.NewRequest(http.MethodGet, "/ui/../secret", nil))
	if bad.Code != http.StatusNotFound {
		t.Fatalf("traversal status=%d want 404", bad.Code)
	}
	if len(assets.opened) != 0 {
		t.Fatalf("traversal request reached asset filesystem: %q", assets.opened)
	}
	good := httptest.NewRecorder()
	serveWebRequest(s, good, httptest.NewRequest(http.MethodGet, "/ui/app.js", nil))
	if good.Code != http.StatusOK || good.Body.String() != "SECRET" {
		t.Fatalf("normal asset status=%d body=%q", good.Code, good.Body.String())
	}
	if got, want := assets.opened, []string{"assets/app.js"}; len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("normal asset Open paths=%q want %q", got, want)
	}
	if got := good.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("asset Cache-Control=%q want no-cache", got)
	}
	if got := good.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("asset X-Content-Type-Options=%q want nosniff", got)
	}
}

func TestServeUICacheHeadersOnIndex(t *testing.T) {
	s, err := New(Options{
		Service: NewAdminService(Ports{}),
		Assets:  fstest.MapFS{"assets/index.html": {Data: []byte("ok")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	recorder := httptest.NewRecorder()
	serveWebRequest(s, recorder, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if recorder.Code != http.StatusOK || recorder.Body.String() != "ok" {
		t.Fatalf("index status=%d body=%q", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("index Cache-Control=%q want no-cache", got)
	}
	if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("index X-Content-Type-Options=%q want nosniff", got)
	}
}

func TestWebTaskOwnerCloseCancelsAndWaitsThroughAdmittedCommit(t *testing.T) {
	owner := newTaskOwner()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})

	if !owner.Run("test", func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
	}, nil) {
		t.Fatal("task was not admitted before close")
	}
	<-started

	closed := make(chan struct{})
	go func() {
		owner.Close()
		close(closed)
	}()

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("close did not cancel the Web task context")
	}
	select {
	case <-closed:
		t.Fatal("close returned before the admitted Web task finished")
	default:
	}

	close(release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("close did not return after the Web task finished")
	}
}

func TestWebTaskOwnerRejectsTasksAfterClose(t *testing.T) {
	owner := newTaskOwner()
	owner.Close()

	ran := make(chan struct{})
	if owner.Run("test", func(context.Context) { close(ran) }, nil) {
		t.Fatal("task was admitted after close")
	}
	select {
	case <-ran:
		t.Fatal("rejected task still ran")
	default:
	}

	owner.Close()
}

func TestLoginSessionStore(t *testing.T) {
	store := newSessionStore()
	id := store.Create("codex", "https://verify.invalid")
	if len(id) != 32 {
		t.Fatalf("session ID length = %d, want 32", len(id))
	}
	update, ok := store.Snapshot(id)
	if !ok || update != (LoginUpdate{State: "pending", Detail: "https://verify.invalid"}) {
		t.Fatalf("initial snapshot = %#v, %v", update, ok)
	}
	if _, ok := store.Snapshot("nope"); ok {
		t.Fatal("unknown session unexpectedly exists")
	}

	want := LoginUpdate{State: "done", Detail: "https://verify.invalid", Result: "user@example.com", Warning: "reload later"}
	if !store.Update(id, want) {
		t.Fatal("update rejected known session")
	}
	if got, ok := store.Snapshot(id); !ok || got != want {
		t.Fatalf("updated snapshot = %#v, %v; want %#v", got, ok, want)
	}
	if store.Update("nope", want) {
		t.Fatal("update accepted unknown session")
	}

	store.GC()
	if _, ok := store.Snapshot(id); !ok {
		t.Fatal("fresh session GC'd prematurely")
	}
}

func TestLoginSessionGC(t *testing.T) {
	store := newSessionStore()
	id := store.Create("aqp", "")
	store.mu.RLock()
	session := store.sessions[id]
	store.mu.RUnlock()
	session.created = time.Now().Add(-20 * time.Minute)

	store.GC()
	if _, ok := store.Snapshot(id); !ok {
		t.Fatal("stale pending session was GC'd while its poll may still be running")
	}
	if !store.Update(id, LoginUpdate{State: "error", Detail: "poll timed out"}) {
		t.Fatal("update rejected stale session")
	}
	store.GC()
	if _, ok := store.Snapshot(id); ok {
		t.Fatal("stale terminal session was not GC'd")
	}
}

func TestContentTypeFor(t *testing.T) {
	cases := map[string]string{
		"page.html": "text/html; charset=utf-8",
		"app.js":    "text/javascript; charset=utf-8",
		"style.css": "text/css; charset=utf-8",
		"icon.svg":  "image/svg+xml",
		"logo.png":  "application/octet-stream",
		"":          "application/octet-stream",
	}
	for name, want := range cases {
		if got := contentTypeFor(name); got != want {
			t.Errorf("contentTypeFor(%q)=%q want %q", name, got, want)
		}
	}
}

func TestParseStatsTime(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"1700000000", 1700000000, true},
		{"2023-11-14T22:13:20Z", 1700000000, true},
		{"bogus", 0, false},
		{"", 0, false},
	}
	for _, current := range cases {
		got, ok := parseStatsTime(current.in)
		if ok != current.ok || (ok && got != current.want) {
			t.Errorf(
				"parseStatsTime(%q)=(%d,%v) want (%d,%v)",
				current.in,
				got,
				ok,
				current.want,
				current.ok,
			)
		}
	}
}

func TestHTTPError(t *testing.T) {
	err := NewHTTPError(503, "unavailable")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatal("NewHTTPError must unwrap to *HTTPError")
	}
	if httpErr.Status != 503 || httpErr.Error() != "unavailable" {
		t.Errorf("HTTPError = %+v", httpErr)
	}
	var nilErr *HTTPError
	if nilErr.Error() != "" {
		t.Error("nil HTTPError must render empty")
	}
}

func TestWritePortErrClassifiesWrappedHTTPError(t *testing.T) {
	recorder := httptest.NewRecorder()
	writePortErr(
		recorder,
		http.StatusInternalServerError,
		errors.Join(errors.New("context"), NewHTTPError(http.StatusConflict, "conflict")),
	)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusConflict)
	}
	if got, want := recorder.Body.String(), `{"error":"conflict"}`; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// TestTailFileLargeFileReadsBackwards: tailFile must return exactly the last n
// lines of a file far larger than the chunk window, including when the window
// boundary cuts a line mid-way.
func TestTailFileLargeFileReadsBackwards(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "big.log")
	var content strings.Builder
	for i := 1; i <= 5000; i++ { // ~200KB, several 64KB chunks
		fmt.Fprintf(&content, "line-%04d padded to a decent length with some filler text\n", i)
	}
	if err := os.WriteFile(file, []byte(content.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := tailFile(file, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"line-4998 padded to a decent length with some filler text",
		"line-4999 padded to a decent length with some filler text",
		"line-5000 padded to a decent length with some filler text",
	}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("tailFile(big, 3) = %v, want %v", got, want)
	}
	// Window smaller than the file but larger than n: same result.
	if got, err := tailFile(file, 5000); err != nil || got[0] != "line-0001 padded to a decent length with some filler text" {
		t.Fatalf("tailFile(big, 5000) first = %v (err %v), want line-0001", got[0], err)
	}
}
