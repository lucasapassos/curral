package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestLabRejectsForeignClient(t *testing.T) {
	server, client, err := labTLS()
	if err != nil {
		t.Fatal(err)
	}
	_, foreign, err := labTLS()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		certs  []tls.Certificate
		wantOK bool
	}{
		{"pinned", client.Certificates, true},
		{"missing", nil, false},
		{"same-SAN-other-key", foreign.Certificates, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var dialer net.Dialer
			conn, err := dialer.DialContext(ctx, "tcp4", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			peer, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			cfg := client.Clone()
			cfg.Certificates = tc.certs
			done := make(chan error, 1)
			go func() { done <- tls.Client(conn, cfg).HandshakeContext(ctx) }()
			serverErr := tls.Server(peer, server).HandshakeContext(ctx)
			clientErr := <-done
			if ctx.Err() != nil || (serverErr == nil) != tc.wantOK || (tc.wantOK && clientErr != nil) {
				t.Fatalf("unexpected TLS handshake: server %v, client %v", serverErr, clientErr)
			}
		})
	}
}

func TestLabReaderRejectsFalseCompletion(t *testing.T) {
	for _, body := range []io.ReadCloser{
		io.NopCloser(bytes.NewReader([]byte("ab"))),
		io.NopCloser(bytes.NewReader([]byte("abcd"))),
		&labHTTPBody{ReadCloser: io.NopCloser(bytes.NewReader([]byte("abc")))},
	} {
		r := &labReader{ctx: t.Context(), body: body, left: 3}
		n, err := io.Copy(io.Discard, r)
		if err != io.ErrUnexpectedEOF || n > 3 {
			t.Fatalf("read %d bytes, error %v", n, err)
		}
	}
}

func TestLabStream(t *testing.T) {
	for _, protocol := range []string{"http", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			payload := bytes.Repeat([]byte("\x00secret\xff"), labChunk+7)
			l, err := Start(protocol, payload)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			for _, truncate := range []bool{false, true, false} {
				r, err := l.Open(t.Context(), truncate)
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r)
				r.Close()
				if truncate {
					if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(data, payload[:len(payload)/2]) {
						t.Fatalf("partial response: %d bytes, %v", len(data), err)
					}
				} else if err != nil || !bytes.Equal(data, payload) {
					t.Fatalf("response: %d bytes, %v", len(data), err)
				}
			}
		})
	}
}

func TestLabCancelReleasesBackpressuredWriter(t *testing.T) {
	for _, protocol := range []string{"http", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			// Buffer every event so the probe itself cannot stall a write.
			started := make(chan int, labLimit/labChunk)
			exited := make(chan error, 1)
			var sent int
			var writeErr error
			probe := &writerProbe{
				wrap: func(write func([]byte) error) func([]byte) error {
					return func(chunk []byte) error {
						started <- sent
						writeErr = write(chunk)
						if writeErr == nil {
							sent += len(chunk)
						}
						return writeErr
					}
				},
				exited: func(err error) { exited <- err },
			}
			l, err := startLab(protocol, make([]byte, labLimit), probe)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, err := l.Open(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var first [1]byte
			if _, err := io.ReadFull(r, first[:]); err != nil {
				t.Fatal(err)
			}

			// Leave the reader open. Wait for the actual transport to stop
			// advancing, allowing different socket and HTTP/2 window sizes.
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			var stalled <-chan time.Time
			var offset int
		wait:
			for {
				select {
				case offset = <-started:
					if offset > 0 {
						stalled = time.After(100 * time.Millisecond)
					}
				case err := <-exited:
					t.Fatalf("writer exited before cancellation: %v", err)
				case <-deadline.C:
					t.Fatal("writer never stalled")
				case <-stalled:
					break wait
				}
			}
			select {
			case err := <-exited:
				t.Fatalf("writer exited before cancellation: %v", err)
			default:
				cancel()
			}
			select {
			case err := <-exited:
				// The deferred notification runs after the sender releases
				// its lock and synchronizes access to sent and writeErr.
				// A late window update can allow another chunk through.
				if err == nil || writeErr == nil || sent < offset || sent >= labLimit {
					t.Fatalf("stalled at %d, sent %d, write error %v, exit error %v", offset, sent, writeErr, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server writer still blocked after client cancellation")
			}
		})
	}
}

func TestLabCancelAndStop(t *testing.T) {
	for _, protocol := range []string{"http", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			l, err := Start(protocol, make([]byte, labLimit))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, err := l.Open(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var b [1]byte
			if _, err = io.ReadFull(r, b[:]); err != nil {
				t.Fatal(err)
			}
			cancel()
			if _, err = r.Read(b[:]); !errors.Is(err, context.Canceled) {
				t.Fatalf("read after cancel: %v", err)
			}
			if _, err = l.Open(ctx, false); !errors.Is(err, context.Canceled) {
				t.Fatalf("open after cancel: %v", err)
			}
			stalled, err := l.Open(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			defer stalled.Close()
			if _, err = io.ReadFull(stalled, b[:]); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { l.Close(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown blocked on stalled reader")
			}
			if _, err = io.Copy(io.Discard, stalled); err == nil {
				t.Fatal("shutdown completed a stalled transfer")
			}
			if _, err = l.Open(t.Context(), false); err == nil {
				t.Fatal("opened closed lab")
			}
		})
	}
}

func TestLabLimits(t *testing.T) {
	if _, err := Start("http://secret", nil); err == nil || err.Error() != "invalid lab configuration" {
		t.Fatalf("unexpected configuration error: %v", err)
	}
	large := make([]byte, labLimit+1)
	for _, p := range []string{"http", "grpc"} {
		if _, err := Start(p, large); err == nil {
			t.Fatal("oversize accepted")
		}
	}
}

func TestLabPeerIdentity(t *testing.T) {
	server, client, err := labTLS()
	if err != nil {
		t.Fatal(err)
	}
	if server.ClientAuth != tls.RequireAndVerifyClientCert || client.InsecureSkipVerify {
		t.Fatal("missing mutual verification")
	}
	for _, pair := range []struct {
		cfg  *tls.Config
		peer *x509.Certificate
	}{
		{server, client.Certificates[0].Leaf}, {client, server.Certificates[0].Leaf},
	} {
		verify := pair.cfg.VerifyConnection
		if err := verify(tls.ConnectionState{PeerCertificates: []*x509.Certificate{pair.peer}}); err != nil {
			t.Fatal(err)
		}
		for _, names := range [][]string{nil, {"*.lab.invalid"}, {"other.lab.invalid"}, {pair.peer.DNSNames[0], "extra.lab.invalid"}} {
			leaf := *pair.peer
			leaf.DNSNames = names
			if verify(tls.ConnectionState{PeerCertificates: []*x509.Certificate{&leaf}}) == nil {
				t.Fatal("accepted unexpected SAN")
			}
		}
	}
}
