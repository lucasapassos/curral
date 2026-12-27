package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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

func publishCoordinatorEpoch(path, epoch string, persistent bool) error {
	err := publishQuotaEpoch(path, epoch)
	if !persistent || !errors.Is(err, os.ErrExist) {
		return err
	}
	// A private volume can outlive a container. Accept only the original
	// publication for this generation and never follow a symlink for reuse.
	info, statErr := os.Lstat(path)
	if statErr != nil || !info.Mode().IsRegular() {
		return err
	}
	file, openErr := os.Open(path)
	if openErr != nil {
		return err
	}
	defer file.Close()
	current, statErr := file.Stat()
	if statErr != nil || !os.SameFile(info, current) {
		return err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, int64(len(epoch)+2)))
	if readErr != nil || string(data) != epoch+"\n" {
		return err
	}
	return nil
}

type coordinatorOptions struct {
	f                    *clusterFlags
	fs                   *flag.FlagSet
	epochPath, readiness *string
	initStore            *bool
	etcd                 server.QuotaEtcdConfig
}

func newCoordinatorOptions() *coordinatorOptions {
	f := &clusterFlags{serveFlags: &serveFlags{}}
	fs := flag.NewFlagSet("curral quota-coordinator", flag.ContinueOnError)
	fs.StringVar(&f.listen, "listen", "", "private TCP listen address (host:port)")
	fs.StringVar(&f.gatewayName, "gateway-name", "", "exact gateway client DNS SAN")
	fs.StringVar(&f.clusterCA, "cluster-ca", "", "private cluster CA file")
	fs.StringVar(&f.clusterCert, "cluster-cert", "", "coordinator server certificate")
	fs.StringVar(&f.clusterKey, "cluster-key", "", "coordinator private key")
	epochPath := fs.String("epoch-file", "", "epoch publication (never overwritten, same etcd epoch reusable)")
	o := &coordinatorOptions{fs: fs, f: f, epochPath: epochPath}
	etcd := &o.etcd
	fs.StringVar(&etcd.Endpoints, "etcd-endpoints", "", "comma-separated HTTPS origins of one etcd v3 cluster")
	fs.StringVar(&etcd.Key, "etcd-key", "", "absolute etcd quota ledger key")
	fs.StringVar(&etcd.CA, "etcd-ca", "", "etcd server CA file")
	fs.StringVar(&etcd.Cert, "etcd-cert", "", "etcd client certificate file")
	fs.StringVar(&etcd.KeyFile, "etcd-key-file", "", "etcd client private key file")
	fs.StringVar(&etcd.TokenFile, "etcd-token-file", "", "optional etcd v3 authorization token file")
	readiness := fs.String("etcd-readiness-listen", "", "optional private HTTP GET /readyz address (host:port)")
	initStore := fs.Bool("etcd-init", false, "create an absent ledger, print its epoch and exit")
	o.readiness, o.initStore = readiness, initStore
	return o
}
func runQuotaCoordinator(args []string) error {
	return coordinatorService(args, false)
}
func coordinatorService(args []string, checkOnly bool) error {
	o := newCoordinatorOptions()
	fs, f := o.fs, o.f
	if err := parseSettings(fs, "quota-coordinator", args); err != nil {
		return err
	}
	epochPath, readiness, initStore, etcd := o.epochPath, o.readiness, o.initStore, o.etcd
	if checkOnly && *initStore {
		return errors.New("check cannot initialize etcd")
	}
	persistent := *initStore || *readiness != "" || etcd != (server.QuotaEtcdConfig{})
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "etcd-endpoints", "etcd-key", "etcd-ca", "etcd-cert", "etcd-key-file", "etcd-token-file", "etcd-readiness-listen":
			persistent = true
		}
	})
	if persistent && (etcd.Endpoints == "" || etcd.Key == "" || etcd.CA == "" || etcd.Cert == "" || etcd.KeyFile == "") {
		return errors.New("etcd requires --etcd-endpoints, --etcd-key, --etcd-ca, --etcd-cert and --etcd-key-file")
	}
	if *initStore {
		if fs.NArg() != 0 || f.listen != "" || *epochPath != "" || *readiness != "" {
			return errors.New("--etcd-init runs without a listener, epoch file or positional arguments")
		}
		epoch, err := server.InitializeQuotaEtcd(etcd)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, epoch)
		return err
	}
	if fs.NArg() != 0 || !clusterDNSName(f.gatewayName) || f.listen == "" || *epochPath == "" || f.clusterCA == "" || f.clusterCert == "" || f.clusterKey == "" {
		return errors.New("quota-coordinator requires --listen, --gateway-name, --cluster-ca, --cluster-cert, --cluster-key and --epoch-file")
	}
	_, config, err := clusterTLS("worker", f)
	if err != nil {
		return err
	}
	if checkOnly {
		if persistent {
			return etcd.Validate()
		}
		return nil
	}
	var handler http.Handler
	var epoch string
	if persistent {
		handler, epoch, err = server.NewEtcdQuotaCoordinator(f.gatewayName, etcd)
		if err != nil {
			return err
		}
	} else {
		handler, epoch = server.NewQuotaCoordinator(f.gatewayName)
	}
	listener, err := net.Listen("tcp", f.listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	var probe net.Listener
	if *readiness != "" {
		probe, err = net.Listen("tcp", *readiness)
		if err != nil {
			return err
		}
		defer probe.Close()
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{
		Handler: handler, TLSConfig: config, Protocols: protocols,
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := publishCoordinatorEpoch(*epochPath, epoch, persistent); err != nil {
		return err
	}
	result := make(chan error, 2)
	var health *http.Server
	if probe != nil {
		health = &http.Server{
			Handler: server.QuotaEtcdReadiness(handler), Protocols: protocols,
			ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 3 * time.Second,
			WriteTimeout: 3 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192,
		}
		defer health.Close()
		go func() { result <- health.Serve(probe) }()
	}
	defer srv.Close()
	go func() { result <- srv.ServeTLS(listener, "", "") }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		if health != nil {
			_ = health.Close()
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
