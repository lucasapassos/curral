package main

import (
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestWorkerBindBeforeFence(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	addr := occupied.Addr().String()
	failed := errors.New("fence locked")
	called := false
	create := func() (http.Handler, error) { called = true; return nil, failed }
	if _, _, err := listenClusterWorker(t.Context(), addr, create); err == nil || called {
		t.Fatal("failed bind attempted fence rotation")
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenClusterWorker(t.Context(), addr, create); !errors.Is(err, failed) {
		t.Fatal("missing handler failure", err)
	}
	listener, _, err := listenClusterWorker(t.Context(), addr, func() (http.Handler, error) { return http.NotFoundHandler(), nil })
	if err != nil {
		t.Fatal("listener leaked on handler failure", err)
	}
	listener.Close()
}

func TestWorkerFenceFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.fence")
	f, err := parseClusterFlags("worker", append(clusterTestArgs(t, "worker"), "--worker-fence-file", path))
	if err != nil || f.workerFenceFile != path {
		t.Fatal("worker fence flag", err)
	}
	for _, mode := range []string{"worker", "gateway"} {
		value := path
		if mode == "worker" {
			value = "relative"
		}
		if _, err := parseClusterFlags(mode, append(clusterTestArgs(t, mode), "--worker-fence-file", value)); err == nil {
			t.Fatal("accepted invalid fence", mode)
		}
	}
}
