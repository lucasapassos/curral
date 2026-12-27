package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
)

const labTrailer = "X-Lab-Complete"

func (l *Lab) startHTTP(ln net.Listener, server, client *tls.Config) {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		Protocols: protocols, Handler: http.HandlerFunc(l.serveHTTP),
		ReadTimeout: labTimeout, WriteTimeout: labTimeout, IdleTimeout: labTimeout,
		MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0),
	}
	tr := &http.Transport{Protocols: protocols, TLSClientConfig: client, DisableCompression: true, MaxResponseHeaderBytes: 8192, IdleConnTimeout: labTimeout}
	url := "https://" + ln.Addr().String() + "/stream"
	l.open = func(ctx context.Context, truncate bool) (io.ReadCloser, error) {
		flag := byte(0)
		if truncate {
			flag = 1
		}
		// RoundTrip avoids redirects. A non-rewindable POST also prevents
		// replay on a stale connection.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, io.NopCloser(bytes.NewReader([]byte{flag})))
		if err != nil {
			return nil, err
		}
		req.ContentLength = 1
		res, err := tr.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if res.StatusCode != http.StatusOK || res.Proto != "HTTP/1.1" {
			res.Body.Close()
			return nil, errLabStream
		}
		return &labHTTPBody{ReadCloser: res.Body, trailer: res.Trailer}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(tls.NewListener(ln, server))
	}()
	l.stop = func() {
		srv.Close()
		tr.CloseIdleConnections()
		<-done
	}
}

func (l *Lab) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var flag [1]byte
	if r.Method != http.MethodPost || r.URL.Path != "/stream" || r.ContentLength != 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := io.ReadFull(r.Body, flag[:]); err != nil || flag[0] > 1 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Trailer", labTrailer)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	err := l.send(r.Context(), flag[0] == 1, func(chunk []byte) error {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
		return rc.Flush()
	})
	if err == nil {
		w.Header().Set(labTrailer, "ok")
	}
}

type labHTTPBody struct {
	io.ReadCloser
	trailer http.Header
}

func (b *labHTTPBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF && b.trailer.Get(labTrailer) != "ok" {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}
