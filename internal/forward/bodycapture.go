// Package bodycapture provides bounded, pass-through response body capture.
package forward

import (
	"bytes"
	"io"
	"sync"
)

// BodyCaptureCallback receives the captured prefix, full byte count, and truncation flag
// when a BodyCaptureReader is closed for the first time.
//
// The captured slice is only valid for the duration of the callback. Callers
// that retain it must copy it.
type BodyCaptureCallback func(captured []byte, total int64, truncated bool)

// maxPooledCaptureBuffers bounds how many capture buffers the free-list
// retains, and maxPooledCaptureBytes bounds the CAPACITY of a pooled buffer:
// a capture larger than the cap is dropped on return instead of pinned —
// without it, a single max_body_bytes-sized response would leave the pool
// holding (and every later small request reusing) megabyte buffers forever.
const (
	maxPooledCaptureBuffers = 8
	maxPooledCaptureBytes   = 64 << 10
)

// captureBuffers is a small bounded free-list of capture buffers. Unlike
// sync.Pool it survives GC cycles: large captures generate enough garbage
// that GC would clear a sync.Pool between requests, forcing the buffer to
// re-grow (and re-allocate ~2x its size) on every request.
var captureBuffers struct {
	mu      sync.Mutex
	buffers []*bytes.Buffer
}

func getCaptureBuffer() *bytes.Buffer {
	captureBuffers.mu.Lock()
	defer captureBuffers.mu.Unlock()
	if n := len(captureBuffers.buffers); n > 0 {
		buffer := captureBuffers.buffers[n-1]
		captureBuffers.buffers[n-1] = nil
		captureBuffers.buffers = captureBuffers.buffers[:n-1]
		return buffer
	}
	return new(bytes.Buffer)
}

func putCaptureBuffer(buffer *bytes.Buffer) {
	if buffer.Cap() > maxPooledCaptureBytes {
		buffer.Reset() // drop the oversized capacity; GC reclaims it
		return
	}
	buffer.Reset()
	captureBuffers.mu.Lock()
	defer captureBuffers.mu.Unlock()
	if len(captureBuffers.buffers) < maxPooledCaptureBuffers {
		captureBuffers.buffers = append(captureBuffers.buffers, buffer)
	}
}

// BodyCaptureReader passes bytes through unchanged while retaining at most max bytes for
// observation. It is intended for one reader goroutine; Close is idempotent
// and invokes the callback and underlying Close at most once.
type BodyCaptureReader struct {
	source    io.ReadCloser
	buffer    *bytes.Buffer // nil when max == 0
	total     int64
	max       int
	truncated bool
	onClose   BodyCaptureCallback
	closeOnce sync.Once
}

// New wraps source with bounded capture. The reader preserves the source's
// Read return values exactly; capture never changes bytes delivered downstream.
func NewBodyCaptureReader(source io.ReadCloser, max int, onClose BodyCaptureCallback) *BodyCaptureReader {
	if max < 0 {
		max = 0
	}
	r := &BodyCaptureReader{source: source, max: max, onClose: onClose}
	if max > 0 {
		r.buffer = getCaptureBuffer()
	}
	return r
}

// capturedLen reports the retained prefix length.
func (r *BodyCaptureReader) capturedLen() int {
	if r.buffer == nil {
		return 0
	}
	return r.buffer.Len()
}

// capturedBytes returns the retained prefix, valid until the callback returns.
func (r *BodyCaptureReader) capturedBytes() []byte {
	if r.buffer == nil {
		return nil
	}
	return r.buffer.Bytes()
}

// Read forwards to the source while retaining a prefix of the returned bytes.
func (r *BodyCaptureReader) Read(buffer []byte) (int, error) {
	n, err := r.source.Read(buffer)
	if n > 0 {
		r.total += int64(n)
		room := r.max - r.capturedLen()
		if room > n {
			room = n
		}
		if room > 0 {
			_, _ = r.buffer.Write(buffer[:room])
		}
		if n > room {
			r.truncated = true
		}
	}
	return n, err
}

// Close invokes the callback once, returns the capture buffer to the pool,
// then closes the source once. The first Close result is returned; subsequent
// calls return nil.
func (r *BodyCaptureReader) Close() error {
	var firstErr error
	r.closeOnce.Do(func() {
		if r.onClose != nil {
			r.onClose(r.capturedBytes(), r.total, r.truncated)
		}
		if r.buffer != nil {
			putCaptureBuffer(r.buffer)
			r.buffer = nil
		}
		firstErr = r.source.Close()
	})
	return firstErr
}
