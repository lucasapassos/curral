package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/engine"
	"github.com/lucasapassos/curral/internal/policy"
)

func clusterSHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func clusterRegularFile(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	return info, nil
}

type clusterSnapshot struct {
	info os.FileInfo
	path string
}

func verifyClusterCatalog(ctx context.Context, cat *config.Catalog) ([]map[string]any, []clusterSnapshot, error) {
	if len(cat.InitSQL)+len(cat.Secrets)+len(cat.Extensions)+len(cat.Settings) != 0 {
		return nil, nil, errors.New("cluster catalog does not support init_sql, secrets, extensions or settings")
	}
	definitions := make([]map[string]any, 0, len(cat.Databases))
	snapshots := make([]clusterSnapshot, 0, len(cat.Databases))
	for i := range cat.Databases {
		db := &cat.Databases[i]
		if err := checkClusterAttachment(*db); err != nil {
			return nil, nil, fmt.Errorf("database %q: %w", db.Name, err)
		}
		path, err := filepath.Abs(db.Path)
		if err == nil {
			path, err = filepath.EvalSymlinks(path)
		}
		if err != nil || !clusterLocalPath(path) {
			return nil, nil, fmt.Errorf("database %q: snapshot must resolve to a local file", db.Name)
		}
		info, digest, err := hashClusterFile(ctx, path, true)
		if err != nil {
			return nil, nil, fmt.Errorf("database %q: %w", db.Name, err)
		}
		snapshot := clusterSnapshot{info: info, path: path}
		if err := snapshot.verify(); err != nil {
			return nil, nil, fmt.Errorf("database %q: %w", db.Name, err)
		}
		db.Path = path
		snapshots = append(snapshots, snapshot)
		definitions = append(definitions, map[string]any{
			"name": db.Name, "schema": db.DefaultSchema(), "type": "duckdb",
			"read_only": true, "cache_ttl_ns": 0, "snapshot_sha256": digest,
		})
	}
	return definitions, snapshots, nil
}

func clusterLocalPath(path string) bool {
	return path != "" && !strings.HasPrefix(path, "//") && !strings.HasPrefix(path, `\\`) &&
		!strings.ContainsAny(strings.TrimPrefix(path, filepath.VolumeName(path)), ":\x00")
}

func checkClusterAttachment(db config.Database) error {
	if !clusterLocalPath(db.Path) || db.CacheDuration() != 0 {
		return errors.New("cluster requires local DuckDB snapshots with caching disabled")
	}
	seen := map[string]bool{}
	for key, value := range db.Options {
		key = strings.ToUpper(key)
		if seen[key] {
			return errors.New("duplicate attachment option")
		}
		seen[key] = true
		switch key {
		case "READ_ONLY":
			if readOnly, ok := value.(bool); !ok || !readOnly {
				return errors.New("attachment must specify boolean READ_ONLY: true")
			}
		case "TYPE":
			typ, ok := value.(string)
			if !ok || !strings.EqualFold(typ, "duckdb") {
				return errors.New("cluster only supports DuckDB attachments")
			}
		default:
			return fmt.Errorf("attachment option %s is unsupported in cluster mode", key)
		}
	}
	if !seen["READ_ONLY"] {
		return errors.New("attachment must specify READ_ONLY: true")
	}
	return nil
}

func (s clusterSnapshot) verify() error {
	if _, err := os.Lstat(s.path + ".wal"); !errors.Is(err, os.ErrNotExist) {
		return errors.New("snapshot WAL must be absent")
	}
	info, err := clusterRegularFile(s.path)
	if err != nil || !os.SameFile(info, s.info) || info.Size() != s.info.Size() || !info.ModTime().Equal(s.info.ModTime()) {
		return errors.New("snapshot changed during startup")
	}
	return nil
}

func hashClusterFile(ctx context.Context, path string, duckDB bool) (os.FileInfo, string, error) {
	before, err := clusterRegularFile(path)
	if err != nil {
		return nil, "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer stop()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if !os.SameFile(before, info) {
		return nil, "", errors.New("file changed while opening it")
	}
	hash := sha256.New()
	if duckDB {
		var header [12]byte
		if _, err := io.ReadFull(file, header[:]); err != nil || string(header[8:]) != "DUCK" {
			return nil, "", errors.New("expected a DuckDB database file")
		}
		hash.Write(header[:])
	}
	n, err := io.Copy(hash, file)
	if err != nil {
		return nil, "", err
	}
	expected := info.Size()
	if duckDB {
		expected -= 12
	}
	if n != expected {
		return nil, "", errors.New("file size changed while hashing it")
	}
	return info, hex.EncodeToString(hash.Sum(nil)), ctx.Err()
}

func loadClusterPolicy(ctx context.Context, f *clusterFlags, workDir string) (*policy.Policy, []map[string]string, error) {
	files := make([]string, 0, len(f.policies))
	digests := make([]map[string]string, 0, len(f.policies))
	seen := make(map[string]bool, len(f.policies))
	auditHash := sha256.New()
	for i, path := range f.policies {
		ext := filepath.Ext(path)
		switch ext {
		case ".rego", ".json", ".yaml", ".yml":
		default:
			return nil, nil, errors.New("--policy requires an explicit Rego, JSON or YAML file in cluster mode")
		}
		absolute, err := filepath.Abs(path)
		if err != nil || !clusterLocalPath(path) || seen[absolute] {
			return nil, nil, errors.New("--policy requires distinct local files")
		}
		seen[absolute] = true
		if _, err := clusterRegularFile(path); err != nil {
			return nil, nil, fmt.Errorf("--policy: %w", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		copyPath := filepath.Join(workDir, fmt.Sprintf("policy-%d%s", i, ext))
		if err := os.WriteFile(copyPath, data, 0600); err != nil {
			return nil, nil, err
		}
		files = append(files, copyPath)
		digests = append(digests, map[string]string{"type": ext, "sha256": clusterSHA256(data)})
		fmt.Fprintf(auditHash, "%s\x00%d\x00", filepath.ToSlash(path), len(data))
		auditHash.Write(data)
	}
	pol, err := policy.LoadQueries(ctx, files, policy.Queries{
		Allow: f.policyQuery, Masks: f.masksQuery, Filters: f.filtersQuery, Limits: f.limitsQuery, Pool: f.poolQuery,
	})
	if err != nil {
		// Compiler errors can contain excerpts of confidential policy data.
		return nil, nil, errors.New("could not compile cluster policy and configured queries")
	}
	// Keep the existing audit fingerprint for the original paths and bytes.
	// The cluster revision uses the path-independent digests above.
	pol.SHA256 = hex.EncodeToString(auditHash.Sum(nil))
	return pol, digests, nil
}

func clusterRevision(f *clusterFlags, executable string, catalog []map[string]any, defaultDB string,
	users *config.Users, modules []map[string]string, filters string, issuers []auth.OIDCConfig,
) (string, error) {
	// The credential verifier file is pinned in memory. Include its digest
	// without putting hashes of individual credentials in the manifest.
	userJSON, err := json.Marshal(users)
	if err != nil {
		return "", err
	}
	providers := make([]map[string]any, 0, len(issuers))
	for _, p := range issuers {
		providers = append(providers, map[string]any{
			"issuer": p.Issuer, "audience": p.Audience, "user_claim": p.UserClaim,
			"roles_claim": p.RolesClaim, "role_prefix": p.RolePrefix, "skew_ns": p.Skew,
			"require_email_verified": p.RequireEmailVerified, "hosted_domains": p.HostedDomains,
		})
	}
	queries := map[string]any{
		"modules": modules, "allow": f.policyQuery, "masks": f.masksQuery, "row_filters": f.filtersQuery, "limits": f.limitsQuery,
	}
	limits := map[string]any{
		"max_body": f.maxBody, "max_rows": f.maxRows, "query_timeout_ns": f.queryTimeout,
		"queue_timeout_ns": 0, "per_user": f.perUserConc, "per_actor": f.perActorConc,
		"http_idle_timeout_ns": f.httpIdleTimeout, "http_progress_timeout_ns": f.httpProgressTimeout,
		"schema_cache_ttl_ns": f.schemaTTL,
		"jwt_bytes":           f.oidcMaxTokenBytes, "auth_max_pending": f.authMaxPending, "auth_cache_ttl_ns": f.authCacheTTL,
		"ip_max_failures": f.ipMaxFail, "user_max_failures": f.userMaxFail,
		"failure_window_ns": f.failWindow, "lockout_ns": f.lockout,
	}
	// JSON sorts map keys. Bind the full pool configuration even for inactive
	// workers and exclude this process's effective DuckDB settings.
	if len(f.workerResources) > 0 {
		limits["worker_resources"] = f.workerResources
	} else {
		limits["threads"] = f.threads
		limits["memory_limit"] = f.memoryLimit
		limits["max_temp_size"] = f.maxTempSize
	}
	manifest := map[string]any{
		"version": 1,
		"build": map[string]any{
			"version": version, "commit": commit, "executable_sha256": executable, "arrow": engine.ArrowAvailable,
		},
		"catalog": map[string]any{
			"default": defaultDB, "databases": catalog, "external_access": false,
			"allowed_paths": []string{}, "extensions": []string{}, "settings": map[string]any{}, "init_sql": []string{},
		},
		"policy":             queries,
		"row_filters_sha256": filters, "row_filters_missing": f.rowFiltersMissing, "mask_salt_version": f.maskSaltSHA256,
		"users_sha256": clusterSHA256(userJSON), "providers": providers,
		"limits":          limits,
		"trusted_proxies": []string(f.trustedProxies),
		"audit": map[string]any{
			"required": true, "sql": f.auditSQL, "queue": f.auditQueue,
			"auth_interval_ns": f.authAuditInterval, "auth_burst": f.authAuditBurst,
		},
	}
	if f.spillHTTPFSSHA256 != "" {
		manifest["spill_httpfs_sha256"] = f.spillHTTPFSSHA256
	}
	if f.quotaCoordinator != "" {
		manifest["quota_coordinator"] = f.quotaCoordinator
		manifest["quota_epoch"] = f.quotaEpoch
	}
	if len(f.admission.Pools) > 0 {
		// JSON orders the worker IDs, so flag order and active inventory do
		// not affect the revision.
		manifest["pools"] = f.admission.Pools
		queries["pool"] = f.poolQuery
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(manifest); err != nil {
		return "", err
	}
	return clusterSHA256(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}
