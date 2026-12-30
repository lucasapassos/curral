// Package transport compares private result streams on loopback only.
package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const (
	labLimit   = 32 << 20
	labChunk   = 32 << 10
	labTimeout = 2 * time.Minute
)

var errLabStream = errors.New("lab stream failed")

// Lab owns both ends of one isolated loopback experiment.
type Lab struct {
	payload []byte
	open    func(context.Context, bool) (io.ReadCloser, error)
	stop    func()
	once    sync.Once
	senders sync.RWMutex
	closed  chan struct{}
	probe   *writerProbe
}

// Tests install a probe before starting either server. Normal transfers
// keep the original write function and incur no per-chunk instrumentation.
type writerProbe struct {
	wrap   func(func([]byte) error) func([]byte) error
	exited func(error)
}

// Start borrows payload, which must remain immutable until Close.
func Start(protocol string, payload []byte) (*Lab, error) {
	return startLab(protocol, payload, nil)
}

func startLab(protocol string, payload []byte, probe *writerProbe) (*Lab, error) {
	if len(payload) > labLimit || (protocol != "http" && protocol != "grpc") {
		return nil, errors.New("invalid lab configuration")
	}
	server, client, err := labTLS()
	if err != nil {
		return nil, errors.New("lab identity setup failed")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("lab listener setup failed")
	}
	l := &Lab{payload: payload, closed: make(chan struct{}), probe: probe}
	if protocol == "http" {
		l.startHTTP(ln, server, client)
	} else if err = l.startGRPC(ln, server, client); err != nil {
		ln.Close()
		return nil, errors.New("lab client setup failed")
	}
	return l, nil
}

// Close interrupts outstanding streams and stops the listener.
func (l *Lab) Close() {
	l.once.Do(func() {
		close(l.closed)
		l.stop()
		// Wait for interrupted writers to release the borrowed bytes.
		l.senders.Lock()
		l.senders.Unlock()
	})
}

// Open starts one transfer. Read through EOF to verify completion and always
// close the reader, including on early termination.
func (l *Lab) Open(parent context.Context, truncate bool) (io.ReadCloser, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	select {
	case <-l.closed:
		return nil, errLabStream
	default:
	}
	ctx, cancel := context.WithTimeout(parent, labTimeout)
	body, err := l.open(ctx, truncate)
	if err != nil {
		cause := ctx.Err()
		cancel()
		if cause != nil {
			return nil, cause
		}
		return nil, errLabStream
	}
	return &labReader{ctx: ctx, cancel: cancel, body: body, left: len(l.payload)}, nil
}

type labReader struct {
	ctx      context.Context
	cancel   context.CancelFunc
	body     io.ReadCloser
	left     int
	terminal error
}

func (r *labReader) Close() error {
	r.cancel()
	if r.body.Close() != nil {
		return errLabStream
	}
	return nil
}

func (r *labReader) Read(p []byte) (int, error) {
	if r.terminal != nil {
		return 0, r.terminal
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.body.Read(p[:min(len(p), labChunk)])
	if n > r.left {
		n = r.left
		err = io.ErrUnexpectedEOF
	}
	r.left -= n
	switch {
	case r.ctx.Err() != nil:
		r.terminal = r.ctx.Err()
	case err == io.EOF && r.left == 0:
		r.terminal = io.EOF
	case err != nil:
		r.terminal = io.ErrUnexpectedEOF
	}
	return n, r.terminal
}

func (l *Lab) send(ctx context.Context, truncate bool, write func([]byte) error) (result error) {
	if l.probe != nil {
		write = l.probe.wrap(write)
		defer func() { l.probe.exited(result) }()
	}
	l.senders.RLock()
	defer l.senders.RUnlock()
	select {
	case <-l.closed:
		return errLabStream
	default:
	}
	data := l.payload
	if truncate {
		data = data[:len(data)/2]
	}
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(data), labChunk)
		if err := write(data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	if truncate {
		return io.ErrUnexpectedEOF
	}
	return nil
}
