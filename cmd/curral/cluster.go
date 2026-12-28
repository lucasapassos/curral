package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"github.com/lucasapassos/curral/internal/audit"
	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/rls"
	"github.com/lucasapassos/curral/internal/server"
	"github.com/lucasapassos/curral/internal/telemetry"
)

func runCluster(mode string, args []string) (err error) {
	return runClusterService(mode, args, false)
}

func runClusterService(mode string, args []string, checkOnly bool) (err error) {
	f, err := parseClusterFlags(mode, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.flightListen != "" && !engine.ArrowAvailable {
		return errors.New("--flight-listen requires a build with -tags duckdb_arrow")
	}
	log, err := newLogger(f.logLevel, f.logFormat)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clientTLS, listenerTLS, err := clusterTLS(mode, f)
	if err != nil {
		return err
	}
	inputs := []string{f.configPath, f.peerCert, f.peerKey, f.catalog, f.users, f.rowFilters, f.maskSaltFile, f.oidcProviders,
		f.clusterCA, f.clusterCert, f.clusterKey, f.tlsCert, f.tlsKey, f.workerFile, f.spillHTTPFS, f.snapshotManifest, f.snapshotKey, f.partitionJobs}
	for _, path := range inputs {
		if path != "" {
			if _, err := clusterRegularFile(path); err != nil {
				return fmt.Errorf("cluster configuration: %w", err)
			}
		}
	}
	if f.maskSalt != "" {
		_ = os.Unsetenv("CURRAL_MASK_SALT")
	}
	cat, err := config.LoadCatalog(f.catalog)
	if err != nil {
		return errors.New("invalid cluster catalog")
	}
	verifyStart := time.Now()
	databases, snapshots, err := verifyClusterCatalog(ctx, cat)
	if err != nil {
		return err
	}
	var snapshotBytes int64
	for _, snapshot := range snapshots {
		snapshotBytes += snapshot.info.Size()
	}
	log.Info("cluster snapshots verified", "bytes", snapshotBytes, "elapsed_ms", time.Since(verifyStart).Milliseconds())
	if f.snapshotManifest != "" {
		if err := checkSnapshotManifest(f.snapshotManifest, f.snapshotKey, cat.Default, databases); err != nil {
			return err
		}
	}
	inputs = append(inputs, f.policies...)
	if err := verifyClusterAuditPath(f.auditLog, inputs, snapshots); err != nil {
		return err
	}
	users, err := config.LoadUsers(f.users)
	if err != nil {
		return errors.New("invalid cluster users configuration")
	}
	if err := validateClusterUsers(users, len(f.admission.Pools) > 0); err != nil {
		return err
	}
	if mode == "gateway" && f.admission.Workloads {
		if err := f.checkWorkloadOwners(users); err != nil {
			return err
		}
	}
	oidcConfigs, issuers, err := clusterOIDCConfigs(f)
	if err != nil {
		return err
	}
	proxies, err := parsePrefixes(f.trustedProxies)
	if err != nil {
		return err
	}
	for i, prefix := range proxies {
		f.trustedProxies[i] = prefix.String()
	}
	configDir, err := os.MkdirTemp("", "curral-cluster-config-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(configDir)) }()
	var spillHTTPFS string
	if f.spillHTTPFS != "" {
		spillHTTPFS, err = stageClusterSpillHTTPFS(ctx, f, configDir)
		if err != nil {
			return fmt.Errorf("--spill-httpfs: %w", err)
		}
	}
	pol, modules, err := loadClusterPolicy(ctx, f, configDir)
	if err != nil {
		return err
	}
	var filtersPath, filtersDigest string
	if f.rowFilters != "" {
		data, err := os.ReadFile(f.rowFilters)
		if err != nil {
			return err
		}
		filtersPath = filepath.Join(configDir, "row-filters.yaml")
		if err := os.WriteFile(filtersPath, data, 0600); err != nil {
			return err
		}
		filtersDigest = clusterSHA256(data)
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	_, buildDigest, err := hashClusterFile(ctx, executable, false)
	if err != nil {
		return fmt.Errorf("cluster build ID: %w", err)
	}
	revision, err := clusterRevision(f, buildDigest, databases, cat.Default, users, modules, filtersDigest, oidcConfigs)
	if err != nil {
		return err
	}
	cfg := server.ClusterConfig{
		Revision: revision, QueryTimeout: f.queryTimeout, Users: users, Issuers: issuers,
		Workers: f.workerOrigins, WorkerResources: f.workerResources, ClientTLS: clientTLS,
		WorkerFenceFile: f.workerFenceFile, WorkerID: f.workerID, GatewayName: f.gatewayName, Capacity: f.maxConcurrency,
		Admission: f.admission, InteractivePrincipals: f.interactivePrincipals,
		WorkloadPrincipals: f.workloadPrincipals(),
		RoutingMode:        f.routingMode,
		QuotaCoordinator:   f.quotaCoordinator, QuotaEpoch: f.quotaEpoch,
		GatewayJournal: f.gatewayJournal,
	}
	if f.partitionJobs != "" {
		cfg.PartitionJobs, err = readPartitionJobs(f.partitionJobs, f.auditLog, cat)
		if err != nil {
			return fmt.Errorf("--partition-jobs: %w", err)
		}
	}
	if f.workerFile != "" {
		cfg.WorkerInventory = f.readWorkerInventory
	}
	limiter := func(maxFailures int) *auth.Limiter {
		return auth.NewLimiter(auth.LimiterConfig{MaxFailures: maxFailures, Window: f.failWindow, Lockout: f.lockout})
	}
	srv := &server.Server{
		Log: log, MaxRows: f.maxRows, MaxBody: f.maxBody, Version: version,
		AuditSQL: f.auditSQL, AuthAuditInterval: f.authAuditInterval, AuthAuditBurst: f.authAuditBurst,
		MaskSalt: f.maskSalt, ServeSkill: server.SkillOff, MCPEnabled: f.mcpEnabled,
		MultipleOIDCIssuers: len(issuers) > 1,
		TrustedProxies:      proxies, AuthMaxPending: f.authMaxPending,
		IPLimiter: limiter(f.ipMaxFail), UserLimiter: limiter(f.userMaxFail),
		MaxConcurrencyPerUser: f.perUserConc, MaxConcurrencyPerActor: f.perActorConc,
	}
	srv.SetAuth(auth.New(users, f.authCacheTTL))
	srv.SetPolicy(pol)
	resourcesIdle := true
	var rules *rls.Rules
	if mode == "worker" {
		spillDir, err := os.MkdirTemp(f.tempDir, "curral-worker-spill-")
		if err != nil {
			return fmt.Errorf("worker spill directory: %w", err)
		}
		defer func() {
			if resourcesIdle {
				err = errors.Join(err, os.RemoveAll(spillDir))
			}
		}()
		eng, err := engine.Open(ctx, cat, engine.Options{
			MaxConcurrency: f.maxConcurrency, QueryTimeout: f.queryTimeout, Threads: f.threads,
			MemoryLimit: f.memoryLimit, TempDir: spillDir, MaxTempSize: f.maxTempSize, SchemaCacheTTL: f.schemaTTL,
			SpillHTTPFS: spillHTTPFS,
		}, log)
		if err != nil {
			return errors.New("could not start worker DuckDB engine with the configured snapshots and limits")
		}
		defer func() {
			if resourcesIdle {
				err = errors.Join(err, eng.Close())
			}
		}()
		srv.Engine = eng
		rules, err = loadRowFilters(ctx, filtersPath, eng, "strict", issuers, log, false, nil)
		if err != nil {
			return errors.New("could not validate worker row filters against the catalog")
		}
		if f.workerTelemetry && !checkOnly {
			telemetryCtx, stopTelemetry := context.WithCancel(ctx)
			defer stopTelemetry()
			cfg.Telemetry = telemetry.Start(telemetryCtx, spillDir)
		}
	} else {
		if filtersPath != "" {
			rules, err = rls.Load(filtersPath)
			if err != nil {
				return errors.New("invalid gateway row filters")
			}
		}
		var oidc auth.TokenAuthenticator
		// Discovery requires a live provider and runs only at startup.
		if !checkOnly && len(oidcConfigs) == 1 {
			oidc, err = auth.NewOIDC(ctx, oidcConfigs[0])
		} else if !checkOnly && len(oidcConfigs) > 1 {
			oidc, err = auth.NewMultiOIDC(ctx, oidcConfigs)
		}
		if err != nil {
			return errors.New("could not initialize configured gateway OIDC providers")
		}
		srv.OIDC = auth.LimitJWTSize(oidc, f.oidcMaxTokenBytes)
	}
	srv.SetRowFilters(rules)
	for _, snapshot := range snapshots {
		if err := snapshot.verify(); err != nil {
			return err
		}
	}
	if checkOnly {
		if f.peerGateway != "" {
			if _, err := clusterPeerTLS(f, clientTLS, listenerTLS); err != nil {
				return err
			}
		}
		log.Info("cluster configuration OK", "mode", mode)
		return nil
	}
	sink, err := audit.Open(f.auditLog, f.auditQueue, log)
	if err != nil {
		return fmt.Errorf("cluster audit: %w", err)
	}
	defer func() {
		if resourcesIdle {
			srv.FlushAuthAudit()
		}
		closed := make(chan error, 1)
		go func() { closed <- sink.Close() }()
		timer := time.NewTimer(f.shutdownDrainTimeout)
		defer timer.Stop()
		select {
		case closeErr := <-closed:
			err = errors.Join(err, closeErr)
		case <-timer.C:
			err = errors.Join(err, errors.New("timed out flushing cluster audit"))
		}
	}()
	// Opening a file does not prove the sink can accept an event.
	probe := make(chan error, 1)
	go func() { probe <- sink.Reopen() }()
	probeCtx, cancelProbe := context.WithTimeout(ctx, f.httpProgressTimeout)
	defer cancelProbe()
	select {
	case err := <-probe:
		if err != nil {
			return fmt.Errorf("cluster audit startup probe: %w", err)
		}
	case <-probeCtx.Done():
		return fmt.Errorf("cluster audit startup probe: %w", probeCtx.Err())
	}
	srv.Audit = sink

	var handler, metricsHandler http.Handler
	if f.gatewayMetricsListen != "" {
		cfg.RegisterGatewayMetrics = func(h http.Handler) { metricsHandler = h }
	}
	var peerSrv *http.Server
	if f.peerGateway != "" {
		peerTLS, err := clusterPeerTLS(f, clientTLS, listenerTLS)
		if err != nil {
			return err
		}
		cfg.PeerGateway, cfg.PeerClientName = f.peerGateway, f.peerClientName
		cfg.RegisterPeerServer = func(ps *http.Server) { peerSrv = ps; ps.TLSConfig = peerTLS }
	}
	var listener, flightListener net.Listener
	var flightSrv *grpc.Server
	if mode == "gateway" {
		if f.flightListen != "" {
			flightListener, err = net.Listen("tcp", f.flightListen)
			if err != nil {
				return fmt.Errorf("--flight-listen: %w", err)
			}
			defer flightListener.Close()
			if listenerTLS == nil && !flightListener.Addr().(*net.TCPAddr).IP.IsLoopback() {
				return errors.New("plaintext gateway Flight SQL listener must bind to loopback")
			}
			handler, flightSrv, err = srv.GatewayWithFlight(ctx, cfg, listenerTLS, f.flightLimits)
		} else {
			handler, err = srv.GatewayHandler(ctx, cfg)
		}
		if err != nil {
			return err
		}
		listener, err = net.Listen("tcp", f.listen)
		if err != nil {
			return fmt.Errorf("--listen: %w", err)
		}
	} else {
		// The audit sink now exists even if both paths were initially absent.
		if f.workerFenceFile != "" {
			if err := verifyClusterAuditPath(f.workerFenceFile, append(inputs, f.auditLog), snapshots); err != nil {
				return fmt.Errorf("--worker-fence-file: %w", err)
			}
		}
		listener, handler, err = listenClusterWorker(ctx, f.listen, func() (http.Handler, error) {
			return srv.WorkerHandler(ctx, cfg)
		})
		if err != nil {
			return err
		}
	}
	defer listener.Close()
	if listenerTLS == nil && !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		return errors.New("plaintext gateway listener must bind to loopback")
	}
	httpSrv := publicHTTPServer(f.serveFlags, handler)
	httpSrv.TLSConfig = listenerTLS
	serveErr := make(chan error, 4)
	var peerListener net.Listener
	if peerSrv != nil {
		peerListener, err = net.Listen("tcp", f.peerListen)
		if err != nil {
			return fmt.Errorf("--peer-listen: %w", err)
		}
		defer peerListener.Close()
	}
	var metricsSrv *http.Server
	if f.gatewayMetricsListen != "" {
		if metricsHandler == nil {
			return errors.New("gateway metrics handler was not registered")
		}
		metricsListener, err := net.Listen("tcp", f.gatewayMetricsListen)
		if err != nil {
			return fmt.Errorf("--metrics-listen: %w", err)
		}
		defer metricsListener.Close()
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", metricsHandler)
		metricsSrv = &http.Server{
			Addr: f.gatewayMetricsListen, Handler: mux, ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout: f.httpIdleTimeout, WriteTimeout: f.httpProgressTimeout,
		}
		go func() {
			serveErr <- fmt.Errorf("gateway metrics: %w", metricsSrv.Serve(metricsListener))
		}()
		log.Info("gateway metrics listening", "addr", metricsListener.Addr())
	}
	if flightSrv != nil {
		go func() { serveErr <- fmt.Errorf("gateway Flight SQL: %w", flightSrv.Serve(flightListener)) }()
		log.Info("gateway Flight SQL listening", "addr", flightListener.Addr(), "tls", listenerTLS != nil)
	}
	if peerSrv != nil {
		go func() { serveErr <- fmt.Errorf("gateway peer: %w", peerSrv.ServeTLS(peerListener, "", "")) }()
	}
	go func() {
		if listenerTLS == nil {
			serveErr <- httpSrv.Serve(listener)
		} else {
			serveErr <- httpSrv.ServeTLS(listener, "", "")
		}
	}()
	if mode == "gateway" {
		go func() {
			tick := time.NewTicker(time.Minute)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					srv.IPLimiter.Sweep()
					srv.UserLimiter.Sweep()
					srv.SweepAuth()
				}
			}
		}()
	}
	log.Info("curral cluster listening", "mode", mode, "addr", listener.Addr(), "revision", revision, "worker_id", f.workerID)
	select {
	case err = <-serveErr:
		stop()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	case <-ctx.Done():
	}
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), f.shutdownTimeout)
	defer cancelShutdown()
	drained := srv.DrainRequests()
	flightDone := stopGRPC(shutdown, flightSrv)
	if mode == "worker" {
		// Keep the private cancellation route reachable while tracked
		// execution is draining.
		waitForShutdown(shutdown, drained)
	}
	if shutdownErr := httpSrv.Shutdown(shutdown); shutdownErr != nil {
		err = errors.Join(err, shutdownErr, httpSrv.Close())
	}
	if peerSrv != nil {
		if shutdownErr := peerSrv.Shutdown(shutdown); shutdownErr != nil {
			err = errors.Join(err, shutdownErr, peerSrv.Close())
		}
	}
	if metricsSrv != nil {
		if shutdownErr := metricsSrv.Shutdown(shutdown); shutdownErr != nil {
			err = errors.Join(err, shutdownErr, metricsSrv.Close())
		}
	}
	drain, cancelDrain := context.WithTimeout(context.Background(), f.shutdownDrainTimeout)
	defer cancelDrain()
	resourcesIdle = waitForShutdown(drain, drained, flightDone)
	if !resourcesIdle {
		return errors.Join(err, drain.Err())
	}
	return err
}

// Bind before constructing the worker. A failed bind must not rotate
// the only durable record of an uncertain predecessor.
func listenClusterWorker(ctx context.Context, addr string, create func() (http.Handler, error)) (net.Listener, http.Handler, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("--listen: %w", err)
	}
	if err := ctx.Err(); err != nil {
		listener.Close()
		return nil, nil, err
	}
	handler, err := create()
	if err != nil {
		listener.Close()
		return nil, nil, err
	}
	return listener, handler, nil
}

func clusterOIDCConfigs(f *clusterFlags) ([]auth.OIDCConfig, []string, error) {
	var providers []config.OIDCProvider
	switch {
	case f.oidcProviders != "":
		if f.oidcAudience != "" || f.oidcUserClaim != "sub" || f.oidcRolesClaim != "roles" ||
			f.oidcSkew != 30*time.Second || !f.oidcVerified || len(f.oidcDomains) != 0 {
			return nil, nil, errors.New("single-provider OIDC settings cannot be combined with --oidc-providers")
		}
		var err error
		providers, err = config.LoadOIDCProviders(f.oidcProviders)
		if err != nil {
			return nil, nil, errors.New("invalid cluster OIDC providers")
		}
		for i := range providers {
			if providers[i].Skew == 0 {
				providers[i].Skew = 30 * time.Second
			}
		}
	case f.oidcIssuer != "":
		providers = []config.OIDCProvider{{
			Issuer: f.oidcIssuer, Audience: f.oidcAudience, UserClaim: f.oidcUserClaim,
			RolesClaim: f.oidcRolesClaim, Skew: f.oidcSkew,
			RequireEmailVerified: &f.oidcVerified, HostedDomains: f.oidcDomains,
		}}
	}
	configs := make([]auth.OIDCConfig, 0, len(providers))
	issuers := make([]string, 0, len(providers))
	for _, p := range providers {
		u, err := url.Parse(p.Issuer)
		if err != nil || p.Audience == "" || u.Hostname() == "" || u.User != nil ||
			u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			(u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname()))) {
			return nil, nil, errors.New("OIDC providers require an issuer URL and audience, with HTTPS outside loopback")
		}
		requireVerified := p.EmailVerificationRequired()
		if f.oidcProviders == "" {
			requireVerified = requireVerified && p.UserClaim == "email"
		}
		if p.UserClaim == "" {
			p.UserClaim = "sub"
		}
		configs = append(configs, auth.OIDCConfig{
			Issuer: p.Issuer, Audience: p.Audience, UserClaim: p.UserClaim, RolesClaim: p.RolesClaim,
			RolePrefix: p.RolePrefix, Skew: p.Skew, RequireEmailVerified: requireVerified,
			HostedDomains: append([]string{}, p.HostedDomains...),
		})
		issuers = append(issuers, p.Issuer)
	}
	return configs, issuers, nil
}

func verifyClusterAuditPath(path string, inputs []string, snapshots []clusterSnapshot) error {
	var target os.FileInfo
	if path == "-" {
		var err error
		target, err = os.Stdout.Stat()
		if err != nil {
			return err
		}
	} else {
		var err error
		target, err = clusterRegularFile(path)
		if errors.Is(err, os.ErrNotExist) {
			// Resolve the parent so an audit file cannot create a snapshot WAL.
			parent, pErr := filepath.EvalSymlinks(filepath.Dir(path))
			if pErr != nil {
				return pErr
			}
			resolved, pErr := filepath.Abs(filepath.Join(parent, filepath.Base(path)))
			if pErr != nil {
				return pErr
			}
			if _, pErr := os.Lstat(path); !errors.Is(pErr, os.ErrNotExist) {
				return errors.New("cluster audit path must not be a dangling symlink")
			}
			for _, snapshot := range snapshots {
				if resolved == snapshot.path+".wal" {
					return errors.New("cluster audit path overlaps a snapshot's WAL")
				}
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("cluster audit output: %w", err)
		}
	}
	for _, snapshot := range snapshots {
		if os.SameFile(target, snapshot.info) {
			return errors.New("cluster audit output overlaps a snapshot")
		}
	}
	for _, input := range inputs {
		if input == "" {
			continue
		}
		if info, err := os.Stat(input); err == nil && os.SameFile(target, info) {
			return errors.New("cluster audit output overlaps a configuration input")
		}
	}
	return nil
}
