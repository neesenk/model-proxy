package catalog

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http/httptrace"
	"strings"
	"sync"
	"time"
)

// fetchProgress times the steps of one fetch, so that a fetch which fails
// says where its time went. Each step is the time it took, counted from the
// end of the step before it; one that never ran — or does not apply, like a
// lookup for an IP literal or a handshake on plain HTTP — is left out, except
// the wait for the response, which is reported even when nothing answered.
// A step ends the first time its hook reports it done, whatever came of it:
// a lookup or a handshake that failed after a long wait is exactly the step
// an operator needs to see.
type fetchProgress struct {
	mu          sync.Mutex
	since       time.Time // when the step under way began
	dns         step
	connect     step
	tls         step
	firstByte   step
	reused      bool
	firstByteAt time.Time // the response's first byte arrived
	decoded     bool      // the transport is decompressing the body: the count is of decoded bytes
	read        int64
	readFor     time.Duration // from the response's first byte to the fetch's end
}

type step struct {
	ran  bool
	took time.Duration
}

func newFetchProgress() *fetchProgress {
	return &fetchProgress{since: time.Now()}
}

// clientTrace reports the steps the transport goes through before the
// response.
func (p *fetchProgress) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		DNSDone:              func(httptrace.DNSDoneInfo) { p.end(&p.dns) },
		ConnectDone:          func(string, string, error) { p.end(&p.connect) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { p.end(&p.tls) },
		GotConn:              func(info httptrace.GotConnInfo) { p.reuse(info.Reused) },
		GotFirstResponseByte: func() { p.end(&p.firstByte) },
	}
}

// end records that step finished now, the first time it is reported.
func (p *fetchProgress) end(s *step) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.ran {
		s.ran, s.took = true, now.Sub(p.since)
		if s == &p.firstByte {
			p.firstByteAt = now
		}
	}
	p.since = now
}

// reuse records that the request was sent on a connection the transport
// already held: there was no lookup, connect or handshake to time.
func (p *fetchProgress) reuse(reused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reused = reused
}

// reader wraps the body the fetch reads and counts every byte of it. The
// count cannot say when the body began to arrive — a decompressor may hold a
// whole member back until the next one is due — so the body's step is timed
// from the response's first byte, not from the first byte read.
func (p *fetchProgress) reader(body io.Reader) io.Reader {
	return &progressReader{progress: p, body: body}
}

type progressReader struct {
	progress *fetchProgress
	body     io.Reader
}

func (r *progressReader) Read(buf []byte) (int, error) {
	n, err := r.body.Read(buf)
	if n > 0 {
		p := r.progress
		p.mu.Lock()
		p.read += int64(n)
		p.mu.Unlock()
	}
	return n, err
}

// fail is err, followed by how far the fetch got: the body's step ends here,
// where the fetch gave up on it.
func (p *fetchProgress) fail(err error) error {
	p.mu.Lock()
	if p.read > 0 {
		p.readFor = time.Since(p.firstByteAt)
	}
	p.mu.Unlock()
	return fmt.Errorf("%w %s", err, p)
}

func (p *fetchProgress) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	steps := make([]string, 0, 6)
	if p.reused {
		steps = append(steps, "reused connection")
	}
	for _, s := range []struct {
		name string
		step step
	}{
		{"dns", p.dns}, {"connect", p.connect}, {"tls", p.tls}, {"first byte", p.firstByte},
	} {
		if s.step.ran {
			steps = append(steps, s.name+" "+short(s.step.took))
		}
	}
	if !p.firstByte.ran {
		steps = append(steps, "first byte none")
	}
	if p.read > 0 {
		body := "body " + size(p.read)
		if p.decoded {
			body += " decoded"
		}
		steps = append(steps, body+" in "+short(p.readFor))
	}
	return "[" + strings.Join(steps, ", ") + "]"
}

// short is a duration to the precision its size reads at.
func short(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Microsecond).String()
	}
	return d.Round(time.Millisecond).String()
}

// size is a byte count the way a log line reads it.
func size(n int64) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%dB", n)
	case n < 1000*1000:
		return fmt.Sprintf("%dKB", (n+999)/1000)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/1e6)
	}
}
