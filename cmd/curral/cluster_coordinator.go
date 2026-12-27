package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lucasapassos/curral/internal/server"
)

// Publish a complete, private file without clobbering an old generation,
// even if two processes try to publish to the same path at once.
func publishQuotaEpoch(path, epoch string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".quota-epoch-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(epoch + "\n")
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Link(file.Name(), path)
}

func runQuotaCoordinator(args []string) error {
	f := &clusterFlags{serveFlags: &serveFlags{}}
	fs := flag.NewFlagSet("curral quota-coordinator", flag.ContinueOnError)
	fs.StringVar(&f.listen, "listen", "", "private TCP listen address (host:port)")
	fs.StringVar(&f.gatewayName, "gateway-name", "", "exact gateway client DNS SAN")
	fs.StringVar(&f.clusterCA, "cluster-ca", "", "private cluster CA file")
	fs.StringVar(&f.clusterCert, "cluster-cert", "", "coordinator server certificate")
	fs.StringVar(&f.clusterKey, "cluster-key", "", "coordinator private key")
	epochPath := fs.String("epoch-file", "", "new file for this generation (never overwritten)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if err := applyEnv(fs); err != nil {
		return err
	}
	if fs.NArg() != 0 || !clusterDNSName(f.gatewayName) || f.listen == "" || *epochPath == "" || f.clusterCA == "" || f.clusterCert == "" || f.clusterKey == "" {
		return errors.New("quota-coordinator requires --listen, --gateway-name, --cluster-ca, --cluster-cert, --cluster-key and --epoch-file")
	}
	_, config, err := clusterTLS("worker", f)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", f.listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	handler, epoch := server.NewQuotaCoordinator(f.gatewayName)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		Handler: handler, TLSConfig: config, Protocols: protocols,
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := publishQuotaEpoch(*epochPath, epoch); err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- srv.ServeTLS(listener, "", "") }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
