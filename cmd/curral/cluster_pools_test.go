package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
)

func clusterPoolTestArgs(t *testing.T, mode string) []string {
	t.Helper()
	return append(clusterTestArgs(t, mode),
		"--pool-worker=interactive=one", "--pool-worker=batch=two", "--policy-pool-query=data.curral.pool",
		"--threads=1", "--memory-limit=128MiB", "--max-temp-size=1GiB")
}

func TestClusterPoolFlags(t *testing.T) {
	for _, mode := range []string{"gateway", "worker"} {
		t.Run(mode, func(t *testing.T) {
			base := clusterPoolTestArgs(t, mode)
			f, err := parseClusterFlags(mode, append(slices.Clone(base), "--policy-limits-query=data.curral.limits",
				"--max-concurrency-per-user=2", "--max-concurrency-per-actor=3"))
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]gateway.Class{"one": gateway.Interactive, "two": gateway.Batch}
			if !maps.Equal(f.admission.Pools, want) || f.poolQuery != "data.curral.pool" ||
				f.limitsQuery != "data.curral.limits" || f.perUserConc != 2 || f.perActorConc != 3 ||
				f.threads != 1 || f.memoryLimit != "128MiB" || f.maxTempSize != "1GiB" {
				t.Fatal("pool configuration differs from the supplied flags")
			}
			for _, tc := range []struct {
				flag, want string
			}{
				{"--pool-worker=batch=one", "more than once"},
				{"--pool-worker=interactive=one", "more than once"},
				{"--pool-worker=adhoc=three", "requires interactive=WORKER_ID or batch=WORKER_ID"},
				{"--pool-worker=batch=bad id", "valid ID"},
				{"--pool-worker=batch=", "valid ID"},
				{"--pool-worker=batch=two=three", "valid ID"},
				{"--pool-worker=batch", "valid ID"},
				{"--policy-pool-query= ", "nonempty policy query"},
				{"--policy-limits-query= ", "nonempty policy query"},
				{"--threads=0", "positive --threads"},
				{"--memory-limit=0MB", "positive --memory-limit"},
				{"--memory-limit=-1", "positive --memory-limit"},
				{"--memory-limit=unlimited", "positive --memory-limit"},
				{"--memory-limit=64MercuryB", "positive --memory-limit"},
				{"--memory-limit=64KB", "positive --memory-limit"},
				{"--memory-limit=0.5B", "positive --memory-limit"},
				{"--max-temp-size=1GiB extra", "positive --max-temp-size"},
				{"--max-temp-size=9999999999TiB", "positive --max-temp-size"},
				{"--max-concurrency-per-user=-1", "--max-concurrency-per-user"},
				{"--max-concurrency-per-actor=-1", "--max-concurrency-per-actor"},
			} {
				if _, err := parseClusterFlags(mode, append(slices.Clone(base), tc.flag)); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s returned %v, want %q", tc.flag, err, tc.want)
				}
			}
			for _, tc := range []struct {
				missing, want string
			}{
				{"--pool-worker=batch=", "at least one binding for each"},
				{"--pool-worker=interactive=", "at least one binding for each"},
				{"--policy-pool-query=", "--pool-worker requires --policy-pool-query"},
				{"--threads=", "positive --threads"},
				{"--memory-limit=", "positive --memory-limit"},
				{"--max-temp-size=", "positive --max-temp-size"},
			} {
				args := slices.DeleteFunc(slices.Clone(base), func(arg string) bool { return strings.HasPrefix(arg, tc.missing) })
				if _, err := parseClusterFlags(mode, args); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("omitting %s returned %v, want %q", tc.missing, err, tc.want)
				}
			}
			args := append(clusterTestArgs(t, mode), "--policy-pool-query=data.curral.pool")
			if _, err := parseClusterFlags(mode, args); err == nil || !strings.Contains(err.Error(), "requires --pool-worker") {
				t.Fatalf("policy query without a mapping returned %v", err)
			}
		})
	}

	gatewayArgs := clusterPoolTestArgs(t, "gateway")
	for _, arg := range []string{"--interactive-principal=basic:reader", "--interactive-slots=0", "--batch-slots=1"} {
		if _, err := parseClusterFlags("gateway", append(slices.Clone(gatewayArgs), arg)); err == nil ||
			!strings.Contains(err.Error(), "cannot be combined") {
			t.Errorf("%s returned %v, want incompatible flag error", arg, err)
		}
	}
	if _, err := parseClusterFlags("gateway", append(slices.Clone(gatewayArgs), "--worker=three=https://localhost:9001")); err == nil ||
		!strings.Contains(err.Error(), `worker "three" requires a --pool-worker binding`) {
		t.Errorf("unmapped static worker returned %v", err)
	}
	if _, err := parseClusterFlags("worker", append(clusterPoolTestArgs(t, "worker"), "--worker-id=three")); err == nil ||
		!strings.Contains(err.Error(), `worker "three" requires a --pool-worker binding`) {
		t.Errorf("unmapped local worker returned %v", err)
	}
}

func TestClusterPoolInventory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inventory.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := slices.DeleteFunc(clusterPoolTestArgs(t, "gateway"), func(arg string) bool {
		return arg == "--worker" || arg == "one=https://localhost:9000"
	})
	args = append(args, "--worker-file="+path)
	unmapped := `{"generation":2,"workers":["three=https://localhost:9002"]}`
	write(unmapped)
	if _, err := parseClusterFlags("gateway", args); err == nil || !strings.Contains(err.Error(), `worker "three"`) {
		t.Fatalf("unmapped startup inventory returned %v", err)
	}
	write(`{"generation":1,"workers":[]}`)
	f, err := parseClusterFlags("gateway", args)
	if err != nil {
		t.Fatal(err)
	}
	write(unmapped)
	if _, err := f.readWorkerInventory(); err == nil || !strings.Contains(err.Error(), `worker "three"`) {
		t.Fatalf("unmapped inventory update returned %v", err)
	}
	write(`{"generation":2,"workers":["two=https://localhost:9001"]}`)
	if inventory, err := f.readWorkerInventory(); err != nil || inventory.Workers["two"] != "https://localhost:9001" {
		t.Fatalf("mapped inventory update returned %v, %v", inventory, err)
	}
}

func TestClusterPoolRevision(t *testing.T) {
	revision := func(mode string, args []string) string {
		t.Helper()
		f, err := parseClusterFlags(mode, args)
		if err != nil {
			t.Fatal(err)
		}
		hash, err := clusterRevision(f, "build", nil, "", &config.Users{}, nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	base := clusterPoolTestArgs(t, "gateway")
	want := revision("gateway", base)
	worker := clusterPoolTestArgs(t, "worker")
	worker = append(worker, "--worker-id=two")
	i, j := slices.Index(worker, "--pool-worker=interactive=one"), slices.Index(worker, "--pool-worker=batch=two")
	worker[i], worker[j] = worker[j], worker[i]
	if got := revision("worker", worker); got != want {
		t.Fatal("cluster roles or binding order changed the revision")
	}
	queued := append(slices.Clone(base), "--queue-per-class=8", "--queue-per-identity=2", "--queue-timeout=2s",
		"--max-active-per-identity=3")
	if got := revision("gateway", queued); got != want {
		t.Fatal("gateway-local queue settings changed the revision")
	}
	for _, flag := range []string{
		"--pool-worker=batch=future", "--policy-pool-query=data.curral.other_pool", "--policy-limits-query=data.curral.limits",
		"--max-concurrency-per-user=1", "--max-concurrency-per-actor=1", "--threads=2",
		"--memory-limit=64MiB", "--max-temp-size=2GiB",
	} {
		if got := revision("gateway", append(slices.Clone(base), flag)); got == want {
			t.Errorf("revision ignored %s", flag)
		}
	}
}

func TestClusterLoadsPoolAndLimitsPolicy(t *testing.T) {
	dir := t.TempDir()
	authz := filepath.Join(dir, "authz.rego")
	if err := os.WriteFile(authz, []byte("package curral\nallow := true\nlimits := {\"max_concurrency\": 2}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := slices.DeleteFunc(clusterPoolTestArgs(t, "worker"), func(arg string) bool {
		return arg == "--policy" || arg == "policy.rego"
	})
	args = append(args, "--policy="+authz, "--policy=../../deploy/cluster/pools.rego", "--policy-limits-query=data.curral.limits")
	f, err := parseClusterFlags("worker", args)
	if err != nil {
		t.Fatal(err)
	}
	pol, _, err := loadClusterPolicy(t.Context(), f, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		roles []string
		want  gateway.Class
	}{
		{[]string{"interactive"}, gateway.Interactive},
		{[]string{"analyst"}, gateway.Batch},
	} {
		if got, err := pol.Pool(t.Context(), map[string]any{"roles": tc.roles}); err != nil || got != string(tc.want) {
			t.Errorf("pool for %v = %q, %v", tc.roles, got, err)
		}
	}
	if limits, err := pol.Limits(t.Context(), map[string]any{}); err != nil || limits.MaxConcurrency != 2 {
		t.Errorf("limits = %v, %v", limits, err)
	}
}
