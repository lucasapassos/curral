package main

import (
	"flag"
	"strings"
	"time"
)

// Fields are a view of the actual command's FlagSet. A new flag must have
// an explicit home here before it becomes part of the versioned file format.
type settingField struct {
	name, path, kind string
	file             bool
	prefix           string // class prefix for a --pool-worker entry
}

func (s settingField) allowsEmptyString() bool {
	return s.path == "gateway.flight.listen"
}

var settingGroups = map[string]string{
	"":                             "catalog",
	"server":                       "http-idle-timeout http-progress-timeout shutdown-timeout shutdown-drain-timeout serve-skill metrics=metrics-listen trustedProxies=trusted-proxy",
	"server.tls":                   "cert=tls-cert key=tls-key",
	"engine":                       "threads memory-limit temp-dir max-temp-size extension-dir external-access allowedPaths=allowed-path schema-cache-ttl spill-httpfs spill-httpfs-sha256",
	"limits":                       "max-concurrency max-concurrency-per-user max-concurrency-per-actor query-timeout max-rows max-body",
	"auth":                         "users maxPending=auth-max-pending cacheTTL=auth-cache-ttl auditInterval=auth-audit-interval auditBurst=auth-audit-burst ipMaxFailures=auth-ip-max-failures userMaxFailures=auth-user-max-failures failureWindow=auth-failure-window lockout=auth-lockout",
	"auth.oidc":                    "issuer=oidc-issuer providers=oidc-providers audience=oidc-audience userClaim=oidc-user-claim rolesClaim=oidc-roles-claim maxTokenBytes=oidc-max-token-bytes skew=oidc-skew requireEmailVerified=oidc-require-email-verified hostedDomains=oidc-hosted-domain",
	"authorization":                "policies=policy query=policy-query limitsQuery=policy-limits-query masksQuery=policy-masks-query rowFiltersQuery=policy-row-filters-query tests=policy-tests row-filters row-filters-missing mask-salt-file mask-salt-sha256",
	"audit":                        "destination=audit-log sql=audit-sql queue=audit-queue",
	"logging":                      "level=log-level format=log-format file=logging",
	"flight":                       "listen=flight-listen maxPatternBytes=flight-max-pattern-bytes maxParameterBytes=flight-max-parameter-bytes maxParameterSets=flight-max-parameter-sets maxMessageBytes=flight-max-message-bytes maxStreams=flight-max-streams",
	"docs":                         "writeQuery=policy-docs-query dir=docs-dir scope=docs-scope validateNames=docs-validate-names validateSQL=docs-validate-sql maxCount=docs-max-count maxBytes=docs-max-bytes maxSQLs=docs-max-sqls sqlValidationTimeout=docs-sql-validation-timeout searchMaxQuestionBytes=docs-search-max-question-bytes search-shortlist",
	"docs.jev":                     "threshold=jev-threshold floor=jev-floor timeout=jev-timeout maxDocumentBytes=jev-max-document-bytes",
	"cluster.tls":                  "ca=cluster-ca cert=cluster-cert key=cluster-key",
	"cluster.quota":                "coordinator=quota-coordinator epoch=quota-epoch",
	"gateway":                      "journal=gateway-journal max-active-per-identity partition-jobs snapshot-manifest snapshot-public-key",
	"gateway.routing":              "mode=routing-mode policy=policy-pool-query",
	"gateway.pools":                "resources=worker-resources",
	"gateway.peer":                 "gateway=peer-gateway listen=peer-listen cert=peer-cert key=peer-key clientName=peer-client-name",
	"gateway.queue":                "perClass=queue-per-class perIdentity=queue-per-identity",
	"gateway.discovery":            "workers=worker path=worker-file",
	"gateway.reservations":         "interactivePrincipals=interactive-principal interactive-slots batch-slots",
	"gateway.workloads.dashboards": "principals=dashboard-principal slots=dashboard-slots",
	"gateway.workloads.etl":        "principals=etl-principal slots=etl-slots",
	"gateway.workloads.agents":     "principals=agent-principal slots=agent-slots",
	"worker":                       "id=worker-id telemetry=worker-telemetry fenceFile=worker-fence-file",
	"quota":                        "epoch-file",
	"quota.etcd":                   "endpoints=etcd-endpoints key=etcd-key ca=etcd-ca cert=etcd-cert keyFile=etcd-key-file tokenFile=etcd-token-file readinessListen=etcd-readiness-listen",
}

// Inline secrets and one-shot maintenance actions stay out of persistent YAML.
func excludedSetting(name string) bool {
	switch name {
	case "config", "mask-salt", "jev-key", "etcd-init":
		return true
	}
	return false
}

func fileSetting(name string) bool {
	switch name {
	case "catalog", "users", "policy", "policy-tests", "row-filters", "mask-salt-file", "agent", "docs-dir", "temp-dir", "extension-dir", "logging", "audit-log", "tls-cert", "tls-key", "oidc-providers",
		"cluster-ca", "cluster-cert", "cluster-key", "peer-cert", "peer-key", "snapshot-manifest", "snapshot-public-key", "worker-file", "worker-fence-file", "gateway-journal", "partition-jobs", "spill-httpfs", "epoch-file", "etcd-ca", "etcd-cert", "etcd-key-file", "etcd-token-file":
		return true
	}
	return false
}

func settingKind(v flag.Value) string {
	if _, ok := v.(*listFlag); ok {
		return "array"
	}
	if g, ok := v.(flag.Getter); ok {
		switch g.Get().(type) {
		case time.Duration:
			return "duration"
		case bool:
			return "boolean"
		case int, int64, uint, uint64:
			return "integer"
		case float64:
			return "number"
		}
	}
	return "string"
}

func settingFields(fs *flag.FlagSet, mode string) map[string]settingField {
	fields := map[string]settingField{}
	add := func(path, name, prefix string) {
		if fl := fs.Lookup(name); fl != nil {
			fields[path] = settingField{name, path, settingKind(fl.Value), fileSetting(name), prefix}
		}
	}
	for group, entries := range settingGroups {
		if strings.HasPrefix(group, "docs") {
			if mode != "documents" {
				continue
			}
			group = strings.TrimPrefix(strings.TrimPrefix(group, "docs"), ".")
		} else if mode == "documents" {
			continue
		}
		if group == "flight" && mode == "gateway" {
			group = "gateway.flight"
		}
		for _, entry := range strings.Fields(entries) {
			key, name, explicit := strings.Cut(entry, "=")
			if !explicit {
				name = entry
				parts := strings.Split(entry, "-")
				key = parts[0]
				for _, part := range parts[1:] {
					key += strings.ToUpper(part[:1]) + part[1:]
				}
			}
			if group != "" {
				key = group + "." + key
			}
			add(key, name, "")
		}
	}
	if mode == "documents" {
		return fields
	}
	if mode == "serve" {
		for _, addon := range []string{"documents", "agent"} {
			key := "addons." + addon + "."
			fields[key+"enabled"] = settingField{path: key + "enabled", kind: "boolean"}
			fields[key+"config"] = settingField{path: key + "config", kind: "string", file: true}
		}
	}
	section := map[string]string{"serve": "server", "gateway": "gateway", "worker": "worker", "quota-coordinator": "quota"}[mode]
	add(section+".listen", "listen", "")
	add(section+".mcp", "mcp", "")
	add(section+".gatewayName", "gateway-name", "")
	if mode == "gateway" {
		add("gateway.queue.timeout", "queue-timeout", "")
		fields["gateway.discovery.type"] = settingField{path: "gateway.discovery.type", kind: "string"}
	} else {
		add("limits.queueTimeout", "queue-timeout", "")
	}
	for _, class := range []string{"interactive", "batch"} {
		add("gateway.pools."+class+".workers", "pool-worker", class+"=")
	}
	return fields
}

func serviceFlags(mode string) *flag.FlagSet {
	switch mode {
	case "serve", "documents":
		fs := flag.NewFlagSet("curral serve", flag.ContinueOnError)
		registerServeFlags(fs, &serveFlags{})
		return fs
	case "quota-coordinator":
		return newCoordinatorOptions().fs
	default:
		return newClusterOptions(mode).fs
	}
}

func settingEnv(name string) string {
	return "CURRAL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}
