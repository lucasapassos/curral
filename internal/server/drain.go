package server

import (
	"net/http"
	"sync"
)

type requestDrain struct {
	mu     sync.Mutex
	active int
	done   chan struct{}
}

func (d *requestDrain) begin() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done != nil {
		return false
	}
	d.active++
	return true
}

func (d *requestDrain) end() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.active--
	if d.active == 0 && d.done != nil {
		close(d.done)
	}
}

// DrainRequests refuses new work and waits for admitted HTTP handlers and
// detached Flight query producers to finish writing audit events.
func (s *Server) DrainRequests() <-chan struct{} {
	d := &s.requests
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done == nil {
		d.done = make(chan struct{})
		if d.active == 0 {
			close(d.done)
		}
	}
	return d.done
}

func (s *Server) trackHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.requests.begin() {
			writeError(w, http.StatusServiceUnavailable, "server is shutting down")
			return
		}
		defer s.requests.end()
		next.ServeHTTP(w, r)
	})
}
