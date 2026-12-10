package catalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The daemon's catalog refresh failed on 2026-12-09 23:12 and 2026-12-10
// 18:19 with "context deadline exceeded ... while reading body" and nothing
// to say which step took the time. models.dev was fine — the host's direct
// route stalled for tens of seconds — and a fetch whose whole budget was the
// 10s the boot path once waited behind it could not survive that.

// stalledSource is a models.dev that signals each request on arrived, then
// does what hold says until the client gives up.
func stalledSource(t *testing.T, hold func(w http.ResponseWriter, r *http.Request)) (server *httptest.Server, arrived <-chan struct{}) {
	t.Helper()
	requests := make(chan struct{}, 16)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		// A server request's context ends on the client's disconnect only
		// once its body has been consumed.
		_, _ = io.Copy(io.Discard, r.Body)
		hold(w, r)
	}))
	t.Cleanup(server.Close)
	return server, requests
}

// awaitSource waits for n requests of the fetches under way.
func awaitSource(t *testing.T, arrived <-chan struct{}, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d never reached the source", i+1)
		}
	}
}

// fetchSteps returns the step timings a failed fetch's error carries, as
// "name duration" entries.
func fetchSteps(t *testing.T, err error) []string {
	t.Helper()
	if err == nil {
		t.Fatal("the fetch did not fail")
	}
	text := err.Error()
	at := strings.LastIndex(text, "[")
	if at < 0 || !strings.HasSuffix(text, "]") {
		t.Fatalf("error %q carries no step timings", text)
	}
	return strings.Split(text[at+1:len(text)-1], ", ")
}

// stepDuration reads the duration of the step named name out of steps, and
// fails when the step is missing.
func stepDuration(t *testing.T, steps []string, name string) time.Duration {
	t.Helper()
	for _, step := range steps {
		if rest, ok := strings.CutPrefix(step, name+" "); ok {
			d, err := time.ParseDuration(rest)
			if err != nil {
				t.Fatalf("step %q has no duration", step)
			}
			return d
		}
	}
	t.Fatalf("steps %q hold no %q", steps, name)
	return 0
}

// bodyStep reads the body step out of steps: how much arrived, whether that
// count is of decoded bytes, and how long the fetch spent on the body.
func bodyStep(t *testing.T, steps []string) (size string, decoded bool, took time.Duration) {
	t.Helper()
	for _, step := range steps {
		if !strings.HasPrefix(step, "body ") {
			continue
		}
		count, duration, ok := strings.Cut(strings.TrimPrefix(step, "body "), " in ")
		if !ok {
			t.Fatalf("body step %q does not read", step)
		}
		d, err := time.ParseDuration(duration)
		if err != nil {
			t.Fatalf("body step %q has no duration", step)
		}
		return strings.TrimSuffix(count, " decoded"), strings.HasSuffix(count, " decoded"), d
	}
	t.Fatalf("steps %q hold no body step", steps)
	return "", false, 0
}

func TestAFetchWithinACallersBoundEndsThere(t *testing.T) {
	server, arrived := stalledSource(t, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers: the client has to give up
	})
	type outcome struct {
		bounded bool
		err     error
	}
	done := make(chan outcome, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _, _, err := FetchHTTPContext(ctx, server.URL, "")
		done <- outcome{bounded: false, err: err}
	}()
	go func() {
		_, _, _, err := FetchHTTPWithin(context.Background(), 150*time.Millisecond, server.URL, "")
		done <- outcome{bounded: true, err: err}
	}()
	awaitSource(t, arrived, 2)

	first := <-done
	if !first.bounded {
		t.Fatalf("the fetch without a caller's bound gave up first (%v): the bound was not the caller's", first.err)
	}
	if !errors.Is(first.err, context.DeadlineExceeded) {
		t.Fatalf("bounded fetch error = %v, want context.DeadlineExceeded", first.err)
	}
	// The other fetch is still under way: its bound is the one the command
	// path always had, not the caller's 150ms.
	select {
	case other := <-done:
		t.Fatalf("FetchHTTPContext ended after the bounded fetch gave up (%v): it no longer keeps its own bound", other.err)
	default:
	}
	cancel()
	if other := <-done; !errors.Is(other.err, context.Canceled) {
		t.Fatalf("canceled fetch error = %v, want context.Canceled", other.err)
	}
}

func TestAFailedFetchSaysWhichStepTookTheTime(t *testing.T) {
	t.Run("the response never comes", func(t *testing.T) {
		server, _ := stalledSource(t, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		_, _, _, err := FetchHTTPWithin(context.Background(), 150*time.Millisecond, server.URL, "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		steps := fetchSteps(t, err)
		stepDuration(t, steps, "connect") // the one step that ran
		for _, step := range steps {
			// Plain HTTP to an IP literal: no lookup, no handshake, and no
			// body step without a byte of it.
			if strings.HasPrefix(step, "dns ") || strings.HasPrefix(step, "tls ") || strings.HasPrefix(step, "body ") {
				t.Errorf("steps %q report a step that never ran", steps)
			}
		}
		if !strings.Contains(err.Error(), "first byte none") {
			t.Fatalf("error %q does not say the response never came", err)
		}
	})

	t.Run("the body stalls after the headers", func(t *testing.T) {
		server, _ := stalledSource(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		_, _, _, err := FetchHTTPWithin(context.Background(), 300*time.Millisecond, server.URL, "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		steps := fetchSteps(t, err)
		stepDuration(t, steps, "first byte") // the response came ...
		stepDuration(t, steps, "connect")
		// ... with 7 bytes of a body, and then sat there until the fetch gave
		// up on it.
		size, decoded, took := bodyStep(t, steps)
		if size != "7B" || decoded {
			t.Errorf("steps %q do not count the 7 plain bytes that arrived", steps)
		}
		if took < 100*time.Millisecond {
			t.Errorf("steps %q do not time the stalled body", steps)
		}
		if strings.Contains(err.Error(), "first byte none") {
			t.Errorf("error %q says no response came, but the headers and 7 bytes did", err)
		}
	})

	t.Run("a body the transport decompresses is counted decoded", func(t *testing.T) {
		server, _ := stalledSource(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			zipped := gzip.NewWriter(w)
			_, _ = zipped.Write([]byte("partial"))
			_ = zipped.Close() // a complete member, on a body that never ends
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		_, _, _, err := FetchHTTPWithin(context.Background(), 300*time.Millisecond, server.URL, "")
		steps := fetchSteps(t, err)
		size, decoded, took := bodyStep(t, steps)
		if size != "7B" || !decoded {
			t.Fatalf("steps %q do not count the 7 decoded bytes as decoded", steps)
		}
		// The member is complete, so a decompressor hands its bytes over only
		// once the body is given up on: the step is still the whole wait.
		if took < 100*time.Millisecond {
			t.Errorf("steps %q time only the moment the decompressor gave up, not the wait for the body", steps)
		}
	})

	t.Run("a TLS handshake is a step", func(t *testing.T) {
		requests := make(chan struct{}, 1)
		server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			requests <- struct{}{}
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		// The client does not trust the server's certificate: the handshake
		// ends in an error, and that is the step the error has to time.
		_, _, _, err := FetchHTTPWithin(context.Background(), 5*time.Second, server.URL, "")
		steps := fetchSteps(t, err)
		if !hasStep(steps, "tls ") || !hasStep(steps, "first byte none") {
			t.Fatalf("steps %q do not time the handshake that failed", steps)
		}
		select {
		case <-requests:
			t.Fatal("the request got past a handshake the client rejected")
		default:
		}
	})

	t.Run("a lookup is a step", func(t *testing.T) {
		server, _ := stalledSource(t, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		// localhost is a name, so the fetch looks it up before it connects.
		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = FetchHTTPWithin(context.Background(), 150*time.Millisecond,
			"http://localhost:"+port, "")
		steps := fetchSteps(t, err)
		stepDuration(t, steps, "dns")
		stepDuration(t, steps, "connect")
	})

	t.Run("a connect that fails is a step", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closed := listener.Addr().String()
		listener.Close() // nothing listens there: the connect is refused
		_, _, _, err = FetchHTTPWithin(context.Background(), 5*time.Second, "http://"+closed, "")
		steps := fetchSteps(t, err)
		stepDuration(t, steps, "connect")
		if !hasStep(steps, "first byte none") {
			t.Errorf("steps %q do not say no response came", steps)
		}
	})

	t.Run("a connection the transport already held has no steps before the response", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if requests.Add(1) == 1 {
				_, _ = io.WriteString(w, "body") // answered in full: the connection is kept for the next fetch
				return
			}
			<-r.Context().Done()
		}))
		t.Cleanup(server.Close)
		if _, _, _, err := FetchHTTPWithin(context.Background(), 5*time.Second, server.URL, ""); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := FetchHTTPWithin(context.Background(), 150*time.Millisecond, server.URL, "")
		steps := fetchSteps(t, err)
		if steps[0] != "reused connection" {
			t.Fatalf("steps %q do not say the connection was the transport's already", steps)
		}
		if hasStep(steps, "dns ") || hasStep(steps, "connect ") {
			t.Errorf("steps %q time a lookup or a connect on a connection that was already held", steps)
		}
		if !hasStep(steps, "first byte none") {
			t.Errorf("steps %q do not say the response never came", steps)
		}
	})

	t.Run("a fetch that succeeds carries no timings", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "body")
		}))
		t.Cleanup(server.Close)
		status, body, _, err := FetchHTTPWithin(context.Background(), 5*time.Second, server.URL, "")
		if err != nil || status != http.StatusOK || string(body) != "body" {
			t.Fatalf("fetch = (%d, %q, %v)", status, body, err)
		}
	})
}

// hasStep reports whether steps hold one that starts with prefix.
func hasStep(steps []string, prefix string) bool {
	for _, step := range steps {
		if strings.HasPrefix(step, prefix) {
			return true
		}
	}
	return false
}

// TestEnsureFreshSaysHowFarAFailedRefreshGot: the warning an operator reads
// carries the fetch's steps — through the same wrap that reports the cause.
func TestEnsureFreshSaysHowFarAFailedRefreshGot(t *testing.T) {
	server, _ := stalledSource(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	path := filepath.Join(t.TempDir(), "cache.json")
	stale := New(map[string]Model{"old": {Context: 1}})
	stale.fetchedAt = time.Now().Add(-2 * DefaultTTL)
	if err := save(path, stale); err != nil {
		t.Fatal(err)
	}
	warnings := new(bytes.Buffer)
	cat, err := EnsureFresh(RefreshOptions{
		CacheFile: path,
		Endpoint:  server.URL,
		Fetch: func(endpoint, etag string) (int, []byte, string, error) {
			return FetchHTTPWithin(context.Background(), 300*time.Millisecond, endpoint, etag)
		},
		Warnings: warnings,
	})
	if err != nil {
		t.Fatal(err)
	}
	if model, ok := cat.Lookup("old"); !ok || model.Context != 1 {
		t.Fatalf("catalog = %+v, want the stale one served", cat)
	}
	for _, want := range []string{"models.dev unreachable", "first byte ", "body 7B in ", "using catalog cached"} {
		if !strings.Contains(warnings.String(), want) {
			t.Errorf("warning %q does not say %q", warnings.String(), want)
		}
	}
	if onDisk, err := load(path); err != nil || onDisk.ETag() != stale.ETag() || time.Since(onDisk.FetchedAt()) < DefaultTTL {
		t.Errorf("disk cache = (%v, %v), want the stale one untouched", onDisk, err)
	}
}
