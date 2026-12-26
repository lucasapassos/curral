package server

import (
	"errors"
	"io"
	"net/http"
	"time"
)

const DefaultHTTPProgressTimeout = 30 * time.Second

// WithHTTPProgress bounds a blocked body read, write or flush. It wraps the
// socket-facing writer so buffering and compression do not hide network I/O.
func WithHTTPProgress(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := &progressWriter{ResponseWriter: w, rc: http.NewResponseController(w), timeout: timeout}
		if r.Body != nil && r.Body != http.NoBody {
			// Also bound net/http's drain when a handler rejects a request
			// without reading its body.
			_ = out.rc.SetReadDeadline(time.Now().Add(timeout))
			r.Body = &progressBody{ReadCloser: r.Body, rc: out.rc, timeout: timeout}
		}
		next.ServeHTTP(out, r)
		// net/http can still write buffered headers, trailers or a final chunk.
		_ = out.rc.SetWriteDeadline(time.Now().Add(timeout))
	})
}

type progressBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	timeout time.Duration
}

func (b *progressBody) Read(p []byte) (int, error) {
	if err := b.rc.SetReadDeadline(time.Now().Add(b.timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

type progressWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func (w *progressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *progressWriter) Write(p []byte) (int, error) {
	const chunkSize = 32 << 10
	total := 0
	for len(p) > 0 {
		if err := w.arm(); err != nil {
			return total, err
		}
		part := p[:min(chunkSize, len(p))]
		n, err := w.ResponseWriter.Write(part)
		total += n
		if err != nil {
			return total, err
		}
		_ = w.rc.SetWriteDeadline(time.Time{})
		if n != len(part) {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

func (w *progressWriter) Flush() { _ = w.FlushError() }

func (w *progressWriter) FlushError() error {
	if err := w.arm(); err != nil {
		return err
	}
	err := w.rc.Flush()
	if err == nil {
		_ = w.rc.SetWriteDeadline(time.Time{})
	}
	return err
}

func (w *progressWriter) arm() error {
	err := w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}
