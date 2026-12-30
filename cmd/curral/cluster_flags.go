package main

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/server"
)

type clusterFlags struct {
	*serveFlags
	configPath                         string
	workerOrigins                      map[string]string
	workerResources                    map[string]gateway.WorkerResources
	workerID, gatewayName              string
	clusterCA, clusterCert, clusterKey string
	maskSaltSHA256                     string
	spillHTTPFS, spillHTTPFSSHA256     string
	admission                          gateway.Admission
	poolQuery                          string
	quotaCoordinator, quotaEpoch       string
	snapshotManifest, snapshotKey      string
	routingMode, partitionJobs         string
	interactivePrincipals              listFlag
	dashboardPrincipals                listFlag
	etlPrincipals                      listFlag
	agentPrincipals                    listFlag
	workerFile, gatewayMetricsListen   string
	workerTelemetry                    bool
	workerFenceFile                    string
	gatewayJournal                     string
	peerGateway, peerListen            string
	peerCert, peerKey, peerClientName  string
}

type clusterOptions struct {
	*clusterFlags
	shared, fs                      *flag.FlagSet
	poolWorkers, resources, workers listFlag
}

func newClusterOptions(mode string) *clusterOptions {
	f := &clusterFlags{serveFlags: &serveFlags{}}
	shared := flag.NewFlagSet("curral serve", flag.ContinueOnError)
	registerServeFlags(shared, f.serveFlags)
	f.auditSQL, f.serveSkill = server.AuditSQLHash, server.SkillOff
	f.listen, f.maxConcurrency, f.queueTimeout = "", 0, 0
	fs := flag.NewFlagSet("curral "+mode, flag.ContinueOnError)
	clusterUsage := map[string]string{
		"listen":                    "TCP listen address in host:port form (required)",
		"catalog":                   "catalog file for immutable DuckDB snapshots with READ_ONLY: true (required)",
		"users":                     "users file with bcrypt password hashes and roles (required). API key concurrency limits require isolated pools",
		"http-idle-timeout":         "HTTP keep-alive idle timeout",
		"http-progress-timeout":     "HTTP timeout for a blocked body read, write or flush",
		"oidc-issuer":               "OIDC issuer for gateway bearer JWT authentication via discovery and JWKS. Empty disables single-issuer authentication",
		"policy-limits-query":       "per-request limits decision, e.g. data.curral.limits (requires isolated pools)",
		"row-filters":               "row-level security file loaded at startup. Changes require a restart",
		"row-filters-missing":       "must be strict. Missing tables abort worker startup",
		"max-concurrency":           "worker capacity for concurrent requests (required, must be positive)",
		"max-concurrency-per-user":  "per-user concurrency limit (requires isolated pools when positive)",
		"max-concurrency-per-actor": "per-actor concurrency limit (requires isolated pools when positive)",
		"query-timeout":             "maximum query duration (must be positive)",
		"schema-cache-ttl":          "how long workers reuse the /v1/schema listing before a background refresh (0 = load on every request)",
		"audit-log":                 "audit destination (required). Use a JSON Lines file or '-' for stdout",
		"audit-sql":                 "SQL audit format (must be hash)",
		"flight-max-parameter-sets": "maximum Flight SQL parameter sets (gateway prepared queries accept one set and updates are disabled)",
		"flight-listen":             "experimental public read-only Flight SQL address (empty disables). Uses the gateway public TLS certificate, required outside loopback",
		"tls-cert":                  "public gateway TLS certificate (PEM, full chain). Required outside loopback. Changes require a restart",
		"tls-key":                   "private key for --tls-cert (PEM). Changes require a restart",
	}
	add := func(names string) {
		for _, name := range strings.Fields(names) {
			fl := shared.Lookup(name)
			usage := clusterUsage[name]
			if usage == "" {
				usage = fl.Usage
			}
			fs.Var(fl.Value, name, usage)
		}
	}
	add(`listen catalog users policy policy-query policy-limits-query policy-masks-query
		policy-row-filters-query row-filters row-filters-missing mask-salt mask-salt-file
		max-concurrency-per-user max-concurrency-per-actor query-timeout max-rows max-body
		auth-max-pending auth-cache-ttl auth-audit-interval auth-audit-burst
		audit-log audit-sql audit-queue
		oidc-issuer oidc-providers oidc-audience oidc-user-claim oidc-roles-claim
		oidc-max-token-bytes oidc-skew oidc-require-email-verified oidc-hosted-domain
		trusted-proxy auth-ip-max-failures auth-user-max-failures auth-failure-window auth-lockout
		log-level log-format http-idle-timeout http-progress-timeout shutdown-timeout shutdown-drain-timeout
		threads memory-limit max-temp-size schema-cache-ttl`)
	fs.StringVar(&f.clusterCA, "cluster-ca", "", "cluster CA bundle (required)")
	fs.StringVar(&f.clusterCert, "cluster-cert", "", "cluster certificate chain (required)")
	fs.StringVar(&f.clusterKey, "cluster-key", "", "cluster private key (required)")
	fs.StringVar(&f.maskSaltSHA256, "mask-salt-sha256", "", "SHA-256 version of the effective mask salt (required with a salt)")
	opts := &clusterOptions{clusterFlags: f, shared: shared, fs: fs}
	fs.Var(&opts.resources, "worker-resources", "ID=THREADS:MEMORY_MIB:TEMP_MIB for every pool worker on every node (repeatable, replaces --threads, --memory-limit and --max-temp-size)")
	fs.StringVar(&f.quotaCoordinator, "quota-coordinator", "", "shared quota service HTTPS origin for dedicated pools")
	fs.StringVar(&f.quotaEpoch, "quota-epoch", "", "pinned 32-character coordinator boot ID")
	if mode == "gateway" {
		add(`mcp flight-listen flight-max-pattern-bytes flight-max-parameter-bytes
			flight-max-parameter-sets flight-max-message-bytes flight-max-streams`)
		fs.StringVar(&f.peerGateway, "peer-gateway", "", "static peer gateway HTTPS DNS origin for coordinated dedicated pools")
		fs.StringVar(&f.peerListen, "peer-listen", "", "private mTLS peer gateway listen address")
		fs.StringVar(&f.peerCert, "peer-cert", "", "peer server certificate chain signed by the cluster CA")
		fs.StringVar(&f.peerKey, "peer-key", "", "peer server private key")
		fs.StringVar(&f.peerClientName, "peer-client-name", "", "exact gateway client certificate DNS SAN for peers")
		fs.StringVar(&f.snapshotManifest, "snapshot-manifest", "", "signed snapshot inventory for comparison with full local verification")
		fs.StringVar(&f.snapshotKey, "snapshot-public-key", "", "trusted Ed25519 public key for the snapshot manifest (PEM)")
	}
	fs.Var(&opts.poolWorkers, "pool-worker", "isolated pool binding interactive=WORKER_ID or batch=WORKER_ID (repeatable, same on every node)")
	fs.Func("policy-pool-query", "Rego decision returning interactive or batch (required with --pool-worker)", func(query string) error {
		if strings.TrimSpace(query) == "" {
			return errors.New("expected a nonempty policy query")
		}
		f.poolQuery = query
		return nil
	})
	fs.Func("spill-httpfs", "absolute path to a local httpfs.duckdb_extension for encrypted spill", func(path string) error {
		if !filepath.IsAbs(path) || !clusterLocalPath(path) || filepath.Base(path) != spillHTTPFSFilename {
			return errors.New("expected an absolute local path named httpfs.duckdb_extension")
		}
		f.spillHTTPFS = path
		return nil
	})
	fs.Func("spill-httpfs-sha256", "lowercase SHA-256 digest of the local spill extension", func(digest string) error {
		if len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			return errors.New("expected 64 lowercase hexadecimal digits")
		}
		f.spillHTTPFSSHA256 = digest
		return nil
	})

	if mode == "worker" {
		add("max-concurrency temp-dir")
		fs.Func("worker-fence-file", "absolute path on durable private local storage for worker restart recovery (Linux)", func(path string) error {
			if !filepath.IsAbs(path) || !clusterLocalPath(path) || filepath.Clean(path) != path || f.workerFenceFile != "" {
				return errors.New("expected one absolute local fence path")
			}
			f.workerFenceFile = path
			return nil
		})
		fs.StringVar(&f.workerID, "worker-id", "", "unique worker identifier (required)")
		fs.StringVar(&f.gatewayName, "gateway-name", "", "exact gateway client certificate DNS SAN (required)")
		fs.BoolVar(&f.workerTelemetry, "worker-telemetry", false, "collect worker resource telemetry (requires --worker-resources)")
	} else {
		add("tls-cert tls-key")
		fs.Func("gateway-journal", "private persistent Linux directory for recovering coordinated quota leases", func(path string) error {
			if !filepath.IsAbs(path) || !clusterLocalPath(path) || filepath.Clean(path) != path || path == "/" || f.gatewayJournal != "" {
				return errors.New("expected one absolute local gateway journal directory")
			}
			f.gatewayJournal = path
			return nil
		})
		fs.Func("partition-jobs", "local JSON file defining experimental batch jobs (requires dedicated pools)", func(path string) error {
			if !clusterLocalPath(path) || strings.TrimSpace(path) == "" || f.partitionJobs != "" {
				return errors.New("expected one local partition jobs file")
			}
			f.partitionJobs = path
			return nil
		})
		fs.StringVar(&f.routingMode, "routing-mode", "off", "dedicated pool query routing experiment (off, shadow, affinity, capacity-shadow, capacity, adaptive-shadow, adaptive)")
		fs.Var(&opts.workers, "worker", "worker ID=https://HOST:PORT (repeatable, required without --worker-file)")
		fs.Func("worker-file", "path to a versioned JSON worker inventory (exclusive with --worker)", func(path string) error {
			if path == "" {
				return errors.New("worker inventory path must be nonempty")
			}
			f.workerFile = path
			return nil
		})
		fs.Var(&f.dashboardPrincipals, "dashboard-principal", "authenticated basic:NAME or api_key:NAME assigned to the dashboard class (repeatable)")
		fs.IntVar(&f.admission.DashboardSlots, "dashboard-slots", 0, "shared gateway slots reserved for the dashboard class")
		fs.Var(&f.etlPrincipals, "etl-principal", "authenticated basic:NAME or api_key:NAME assigned to the etl class (repeatable)")
		fs.IntVar(&f.admission.ETLSlots, "etl-slots", 0, "shared gateway slots reserved for the etl class")
		fs.Var(&f.agentPrincipals, "agent-principal", "authenticated basic:NAME or api_key:NAME assigned to the agent class (repeatable)")
		fs.IntVar(&f.admission.AgentSlots, "agent-slots", 0, "shared gateway slots reserved for the agent class")
		fs.Var(&f.interactivePrincipals, "interactive-principal", "authenticated basic:NAME or api_key:NAME assigned to the interactive class (repeatable)")
		fs.IntVar(&f.admission.InteractiveSlots, "interactive-slots", 0, "slots reserved for the interactive class")
		fs.IntVar(&f.admission.BatchSlots, "batch-slots", 0, "slots reserved for the batch class")
		fs.IntVar(&f.admission.QueuePerClass, "queue-per-class", 0, "maximum waiting requests per class (0 disables queueing)")
		fs.IntVar(&f.admission.QueuePerIdentity, "queue-per-identity", 0, "maximum waiting requests per authenticated identity")
		fs.IntVar(&f.admission.MaxPerIdentity, "max-active-per-identity", 0, "maximum active requests per authenticated identity (0 disables the cap)")
		fs.DurationVar(&f.admission.QueueTimeout, "queue-timeout", 0, "maximum wait for gateway admission, measured from request arrival")
		fs.StringVar(&f.gatewayMetricsListen, "metrics-listen", "", "separate Prometheus listener at a literal loopback IP and TCP port (empty disables)")
	}
	return opts
}

func parseClusterFlags(mode string, args []string) (*clusterFlags, error) {
	if mode != "gateway" && mode != "worker" {
		return nil, errors.New("invalid cluster mode")
	}
	opts := newClusterOptions(mode)
	fs, shared, f := opts.fs, opts.shared, opts.clusterFlags
	if err := parseSettings(fs, mode, args); err != nil {
		return nil, err
	}
	poolWorkers, resources, workers := opts.poolWorkers, opts.resources, opts.workers
	var unsupported string
	shared.VisitAll(func(fl *flag.Flag) {
		env := "CURRAL_" + strings.ToUpper(strings.ReplaceAll(fl.Name, "-", "_"))
		if _, set := os.LookupEnv(env); fs.Lookup(fl.Name) == nil && set && unsupported == "" {
			unsupported = env
		}
	})
	for _, name := range []string{"peer-gateway", "peer-listen", "peer-cert", "peer-key", "peer-client-name", "worker", "worker-id", "gateway-name", "worker-telemetry", "worker-fence-file", "worker-file", "interactive-principal", "snapshot-manifest", "snapshot-public-key",
		"dashboard-principal", "etl-principal", "agent-principal", "dashboard-slots", "etl-slots", "agent-slots",
		"interactive-slots", "batch-slots", "queue-per-class", "queue-per-identity", "max-active-per-identity", "routing-mode", "partition-jobs"} {
		env := "CURRAL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if _, set := os.LookupEnv(env); fs.Lookup(name) == nil && set && unsupported == "" {
			unsupported = env
		}
	}
	if unsupported != "" {
		return nil, fmt.Errorf("%s is unsupported on %s", unsupported, mode)
	}
	f.configPath = fs.Lookup("config").Value.String()
	if (f.spillHTTPFS == "") != (f.spillHTTPFSSHA256 == "") {
		return nil, errors.New("--spill-httpfs and --spill-httpfs-sha256 must be supplied together")
	}
	if f.maskSaltFile != "" {
		if _, err := clusterRegularFile(f.maskSaltFile); err != nil {
			return nil, fmt.Errorf("--mask-salt-file: %w", err)
		}
	}
	if _, err := validateServeFlags(fs, f.serveFlags); err != nil {
		return nil, err
	}
	if f.auditLog == "" || f.clusterCA == "" || f.clusterCert == "" || f.clusterKey == "" {
		return nil, errors.New("--audit-log, --cluster-ca, --cluster-cert and --cluster-key are required")
	}
	if f.auditSQL != server.AuditSQLHash || f.auditQueue < 1 {
		return nil, errors.New("cluster audit requires --audit-sql=hash and a positive --audit-queue")
	}
	pools, err := parseClusterPoolWorkers(poolWorkers)
	if err != nil {
		return nil, err
	}
	f.admission.Pools = pools
	f.workerResources, err = parseWorkerResources(resources, pools)
	if err != nil {
		return nil, err
	}
	if (f.snapshotManifest == "") != (f.snapshotKey == "") {
		return nil, errors.New("--snapshot-manifest and --snapshot-public-key require each other")
	}
	if f.gatewayJournal != "" && f.quotaCoordinator == "" {
		return nil, errors.New("--gateway-journal requires --quota-coordinator")
	}
	if f.quotaCoordinator != "" || f.quotaEpoch != "" {
		if len(pools) == 0 || f.admission.MaxPerIdentity != 0 {
			return nil, errors.New("--quota-coordinator requires dedicated pools and no gateway-local --max-active-per-identity")
		}
		origins, err := parseWorkerOrigins([]string{"coordinator=" + f.quotaCoordinator})
		if err != nil || origins["coordinator"] != f.quotaCoordinator || len(f.quotaEpoch) != 32 || strings.Trim(f.quotaEpoch, "0123456789abcdef") != "" {
			return nil, errors.New("expected --quota-coordinator https://lowercase-dns-name:PORT and --quota-epoch with 32 lowercase hex characters")
		}
	}
	if clusterFlagsSet(fs, "peer-gateway", "peer-listen", "peer-cert", "peer-key", "peer-client-name") {
		if err := validatePeerFlags(f); err != nil {
			return nil, err
		}
	}
	if err := validateClusterPools(fs, f); err != nil {
		return nil, err
	}
	if f.queryTimeout <= 0 || f.maxBody <= 0 || f.maxBody > (math.MaxInt64-(64<<10))/6 || f.maxRows < 0 {
		return nil, errors.New("cluster requires positive --query-timeout, bounded positive --max-body and nonnegative --max-rows")
	}
	if f.rowFiltersMissing != "strict" || strings.TrimSpace(f.policyQuery) == "" {
		return nil, errors.New("cluster requires strict row-filter validation and a nonempty --policy-query")
	}
	if f.schemaTTL < 0 || f.threads < 0 || f.authCacheTTL < 0 || f.oidcSkew < 0 ||
		f.ipMaxFail < 0 || f.userMaxFail < 0 || f.failWindow <= 0 || f.lockout <= 0 {
		return nil, errors.New("invalid cluster engine or authentication limits")
	}
	if f.logFormat != "text" && f.logFormat != "json" {
		return nil, errors.New("--log-format must be text or json")
	}
	if err := validateClusterListener("listen", f.listen, mode == "gateway" && f.tlsCert == ""); err != nil {
		return nil, err
	}
	if f.flightListen != "" {
		if err := validateClusterListener("flight-listen", f.flightListen, f.tlsCert == ""); err != nil {
			return nil, err
		}
		limits := f.flightLimits
		if limits.PatternBytes <= 0 || limits.ParameterBytes <= 0 || limits.ParameterSets <= 0 ||
			limits.MessageBytes <= 0 || limits.Streams == 0 || limits.Streams > math.MaxUint32 {
			return nil, errors.New("Flight SQL limits must be positive and --flight-max-streams must not exceed 4294967295")
		}
	}
	if mode == "worker" {
		if !validWorkerID(f.workerID) || !clusterDNSName(f.gatewayName) || f.maxConcurrency <= 0 || f.maxConcurrency == math.MaxInt {
			return nil, errors.New("worker requires --worker-id, a DNS --gateway-name and positive --max-concurrency")
		}
		if err := f.validatePoolWorker(f.workerID); err != nil {
			return nil, err
		}
		if f.workerTelemetry && len(f.workerResources) == 0 {
			return nil, errors.New("--worker-telemetry requires --worker-resources")
		}
		if r, ok := f.workerResources[f.workerID]; ok {
			f.threads = r.Threads
			f.memoryLimit = strconv.Itoa(r.MemoryMiB) + "MiB"
			f.maxTempSize = strconv.Itoa(r.TempMiB) + "MiB"
		}
	} else {
		if f.partitionJobs != "" && len(pools) == 0 {
			return nil, errors.New("--partition-jobs requires dedicated pools")
		}
		if f.routingMode == "" {
			return nil, errors.New("--routing-mode must be off, shadow, affinity, capacity-shadow, capacity, adaptive-shadow or adaptive")
		}
		if err := server.ValidateRoutingMode(f.routingMode, len(pools) > 0, f.gatewayMetricsListen != ""); err != nil {
			return nil, err
		}
		switch f.routingMode {
		case "capacity", "capacity-shadow", "adaptive", "adaptive-shadow":
			if len(f.workerResources) == 0 {
				return nil, fmt.Errorf("--routing-mode %s requires --worker-resources", f.routingMode)
			}
		}
		if clusterFlagsSet(fs, "dashboard-principal", "etl-principal", "agent-principal", "dashboard-slots", "etl-slots", "agent-slots") {
			if clusterFlagsSet(fs, "interactive-principal", "interactive-slots", "batch-slots", "pool-worker") {
				return nil, errors.New("workload flags cannot be combined with legacy admission flags or dedicated pools")
			}
			f.admission.Workloads = true
			if _, err := gateway.NewScheduler(f.admission); err != nil {
				return nil, err
			}
			if _, err := f.workloadPrincipals().Bindings(f.admission, f.interactivePrincipals); err != nil {
				return nil, err
			}
		}
		if err := validateGatewayFlags(f); err != nil {
			return nil, err
		}
		if f.workerFile == "" {
			f.workerOrigins, err = parseWorkerOrigins(workers)
			if err != nil {
				return nil, err
			}
			if err := f.validatePoolWorkers(f.workerOrigins); err != nil {
				return nil, err
			}
		} else {
			if len(workers) != 0 {
				return nil, errors.New("--worker and --worker-file are mutually exclusive")
			}
			if _, err := f.readWorkerInventory(); err != nil {
				return nil, err
			}
		}
	}
	if (f.maskSalt != "" || f.maskSaltSHA256 != "") && (f.maskSalt == "" || clusterSHA256([]byte(f.maskSalt)) != f.maskSaltSHA256) {
		return nil, errors.New("--mask-salt-sha256 must match the configured mask salt")
	}
	return f, nil
}

func validateClusterListener(name, address string, plaintextGateway bool) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("--%s must be a host:port address", name)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("--%s must use a numeric TCP port", name)
	}
	if plaintextGateway && !loopbackHost(host) {
		return fmt.Errorf("--%s: a gateway outside loopback requires --tls-cert and --tls-key", name)
	}
	return nil
}

func loopbackHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || (err == nil && ip.Unmap().IsLoopback())
}

func validWorkerID(id string) bool {
	return id != "" && len(id) <= 253 &&
		strings.IndexFunc(id, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '=' }) < 0
}

func clusterDNSName(name string) bool {
	if name == "" || len(name) > 253 || net.ParseIP(name) != nil {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.IndexFunc(label, func(r rune) bool {
				return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
			}) >= 0 {
			return false
		}
	}
	return true
}

func parseWorkerOrigins(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, errors.New("at least one --worker ID=https://HOST:PORT is required")
	}
	workers, origins := make(map[string]string, len(entries)), make(map[string]bool, len(entries))
	for _, entry := range entries {
		id, raw, ok := strings.Cut(entry, "=")
		if !ok || !validWorkerID(id) {
			return nil, errors.New("--worker must be ID=https://HOST:PORT with a valid ID")
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || !clusterDNSName(u.Hostname()) || u.User != nil ||
			u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
			return nil, errors.New("--worker requires a direct HTTPS DNS origin with no credentials, path, query or fragment")
		}
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return nil, errors.New("--worker requires an explicit positive TCP port")
		}
		origin := "https://" + net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.FormatUint(port, 10))
		if _, exists := workers[id]; exists || origins[origin] {
			return nil, errors.New("--worker IDs and origins must be unique")
		}
		workers[id], origins[origin] = origin, true
	}
	return workers, nil
}

func validateClusterUsers(users *config.Users, isolatedPools bool) error {
	if isolatedPools {
		return nil
	}
	for _, key := range users.APIKeys {
		if key.MaxConcurrency != 0 {
			return errors.New("cluster does not support API key concurrency limits")
		}
	}
	return nil
}

func (f *clusterFlags) workloadPrincipals() server.WorkloadPrincipals {
	return server.WorkloadPrincipals{Dashboard: f.dashboardPrincipals, ETL: f.etlPrincipals, Agent: f.agentPrincipals}
}

// A typo in a binding could reserve capacity that no caller can ever use.
func (f *clusterFlags) checkWorkloadOwners(users *config.Users) error {
	known := make(map[string]bool)
	for _, user := range users.Users {
		known["basic:"+user.Name] = true
	}
	for _, key := range users.APIKeys {
		known["api_key:"+key.Name] = true
	}
	for _, group := range []struct {
		name   string
		owners listFlag
	}{
		{"dashboards", f.dashboardPrincipals}, {"etl", f.etlPrincipals}, {"agents", f.agentPrincipals},
	} {
		for i, owner := range group.owners {
			if !known[owner] {
				return fmt.Errorf("gateway.workloads.%s.principals[%d] is missing from the users file", group.name, i)
			}
		}
	}
	return nil
}
