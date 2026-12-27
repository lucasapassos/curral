package main

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
)

func resourcePoolArgs(t *testing.T, mode string) []string {
	t.Helper()
	return append(clusterTestArgs(t, mode), "--pool-worker=interactive=one", "--pool-worker=batch=two",
		"--policy-pool-query=data.curral.pool")
}

func TestWorkerResourceFlags(t *testing.T) {
	const one = "--worker-resources=one=1:128:512"
	const two = "--worker-resources=two=4:1024:4096"
	want := map[string]gateway.WorkerResources{
		"one": {Threads: 1, MemoryMiB: 128, TempMiB: 512},
		"two": {Threads: 4, MemoryMiB: 1024, TempMiB: 4096},
	}
	revision := func(mode string, args []string) string {
		t.Helper()
		f, err := parseClusterFlags(mode, args)
		if err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(f.workerResources, want) {
			t.Fatalf("resources = %v, want %v", f.workerResources, want)
		}
		switch f.workerID {
		case "one":
			if f.threads != 1 || f.memoryLimit != "128MiB" || f.maxTempSize != "512MiB" || f.maxConcurrency != 2 {
				t.Fatal("wrong engine limits for one")
			}
		case "two":
			if f.threads != 4 || f.memoryLimit != "1024MiB" || f.maxTempSize != "4096MiB" || f.maxConcurrency != 3 {
				t.Fatal("wrong engine limits for two")
			}
		}
		hash, err := clusterRevision(f, "build", nil, "", &config.Users{}, nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	base := append(resourcePoolArgs(t, "gateway"), one, two)
	hash := revision("gateway", base)
	if revision("worker", append(resourcePoolArgs(t, "worker"), two, one)) != hash ||
		revision("worker", append(resourcePoolArgs(t, "worker"), one, two, "--worker-id=two", "--max-concurrency=3")) != hash {
		t.Fatal("resource order, worker-local limits or capacity changed the shared revision")
	}
	if revision("worker", append(resourcePoolArgs(t, "worker"), one, two, "--worker-telemetry")) != hash {
		t.Fatal("worker telemetry changed the shared revision")
	}
	for _, mode := range []string{"capacity", "capacity-shadow", "adaptive", "adaptive-shadow"} {
		routing := "--routing-mode=" + mode
		const metrics = "--metrics-listen=127.0.0.1:9991"
		if revision("gateway", append(slices.Clone(base), metrics, routing)) != hash {
			t.Fatal("gateway routing changed the shared revision")
		}
		for _, args := range [][]string{
			append(slices.Clone(base), routing),
			append(slices.Clone(base), "--metrics-listen=0.0.0.0:9991", routing),
			append(resourcePoolArgs(t, "gateway"), one, metrics, routing),
			append(clusterPoolTestArgs(t, "gateway"), metrics, routing),
			append(clusterTestArgs(t, "gateway"), metrics, routing),
		} {
			if _, err := parseClusterFlags("gateway", args); err == nil {
				t.Errorf("accepted incomplete routing configuration %v", args)
			}
		}
	}
	t.Setenv("CURRAL_WORKER_RESOURCES", "two=4:1024:4096,one=1:128:512")
	if revision("gateway", resourcePoolArgs(t, "gateway")) != hash {
		t.Fatal("environment changed the shared revision")
	}
	// The gateway inventory only lists one. Changes to two must still
	// invalidate the revision before that worker joins.
	want["two"] = gateway.WorkerResources{Threads: 4, MemoryMiB: 1025, TempMiB: 4096}
	if revision("gateway", append(resourcePoolArgs(t, "gateway"), one, "--worker-resources=two=4:1025:4096")) == hash {
		t.Fatal("revision ignored an inactive worker's memory budget")
	}
}

func TestWorkerTelemetryFlags(t *testing.T) {
	const one = "--worker-resources=one=1:128:512"
	const two = "--worker-resources=two=4:1024:4096"
	const optIn = "--worker-telemetry"
	worker := resourcePoolArgs(t, "worker")
	complete := append(slices.Clone(worker), one, two)
	check := func(args []string, want bool) {
		t.Helper()
		f, err := parseClusterFlags("worker", args)
		if err != nil {
			t.Fatal(err)
		}
		if f.workerTelemetry != want {
			t.Errorf("worker telemetry = %t, want %t", f.workerTelemetry, want)
		}
	}
	reject := func(mode string, args []string, want string) {
		t.Helper()
		if _, err := parseClusterFlags(mode, args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("expected %s error for %v, got %v", want, args, err)
		}
	}
	check(complete, false)
	check(append(slices.Clone(complete), optIn), true)
	check(append(clusterTestArgs(t, "worker"), optIn+"=false"), false)
	reject("worker", append(clusterPoolTestArgs(t, "worker"), optIn), "--worker-telemetry requires --worker-resources")
	reject("worker", append(slices.Clone(worker), one, optIn), "--worker-resources")
	gateway := append(resourcePoolArgs(t, "gateway"), one, two)
	reject("gateway", append(slices.Clone(gateway), optIn), "worker-telemetry")

	t.Setenv("CURRAL_WORKER_TELEMETRY", "true")
	check(complete, true)
	check(append(slices.Clone(complete), optIn+"=false"), false)
	reject("gateway", gateway, "CURRAL_WORKER_TELEMETRY is unsupported on gateway")
}

func TestWorkerResourceValidation(t *testing.T) {
	for _, mode := range []string{"worker", "gateway"} {
		t.Run(mode, func(t *testing.T) {
			const one = "--worker-resources=one=1:1:1"
			const two = "--worker-resources=two=65535:2147483647:2147483647"
			base := append(resourcePoolArgs(t, mode), one)
			if _, err := parseClusterFlags(mode, append(slices.Clone(base), two)); err != nil {
				t.Fatal(err)
			}
			reject := func(args []string) {
				t.Helper()
				if _, err := parseClusterFlags(mode, args); err == nil || !strings.Contains(err.Error(), "--worker-resources") {
					t.Errorf("expected resource error for %v, got %v", args, err)
				}
			}
			reject(append(clusterTestArgs(t, mode), one))
			reject(base)
			reject(append(slices.Clone(base), two, one))
			for _, value := range []string{"", "=1:2:3", "bad id=1:2:3", "other=1:2:3", "two=1:2", "two=1:2:3:4",
				"two=0:1:1", "two=1:0:1", "two=1:1:0", "two=+1:2:3", "two=1:-2:3", "two=1:2: 3",
				"two=1:2MiB:3", "two=1:2:3.0", "two=0x1:2:3", "two=65536:1:1", "two=1:2147483648:1",
				"two=1:1:2147483648", "two=1:1:18446744073709551617"} {
				reject(append(slices.Clone(base), "--worker-resources="+value))
			}
			for _, flag := range []string{"threads=0", "memory-limit=", "max-temp-size="} {
				reject(append(slices.Clone(base), two, "--"+flag))
				name, value, _ := strings.Cut(flag, "=")
				t.Run(name, func(t *testing.T) {
					t.Setenv("CURRAL_"+strings.ToUpper(strings.ReplaceAll(name, "-", "_")), value)
					reject(append(slices.Clone(base), two))
				})
			}
		})
	}
}

func TestClusterResourceMismatch(t *testing.T) {
	if testing.Short() || os.Getenv("CURRAL_CLUSTER_MIXED_LOAD") != "1" {
		t.Skip("set CURRAL_CLUSTER_MIXED_LOAD=1 to exercise worker resource agreement")
	}
	f, _, _, _ := m4Fixture(t)
	ports := clusterPorts(t, 4)
	private := clusterHTTPClient(t, f.roots, &f.gatewayCert.pair)
	flags := []string{"--pool-worker=interactive=a", "--pool-worker=batch=b", "--policy-pool-query=data.curral.pool",
		"--worker-resources=a=1:128:512", "--worker-resources=b=2:256:1024"}
	a := f.m4Worker(t, "a", "a", ports[0], flags)
	b := f.m4Worker(t, "b", "b", ports[1], flags)
	if clusterWorkerReady(t, a, private, "a").Revision != clusterWorkerReady(t, b, private, "b").Revision {
		t.Fatal("workers with different local limits disagree")
	}
	// Only b's resources differ, and b is absent from this inventory.
	mismatch := append(slices.Clone(flags[:len(flags)-1]), "--worker-resources=b=2:257:1024", "--worker=a="+a.url)
	f.start(t, "gateway", "mismatch", ports[2], f.catalog, f.filters, f.gatewayCert, mismatch...).rejectStartup(t)
	g := f.start(t, "gateway", "matching", ports[3], f.catalog, f.filters, f.gatewayCert,
		append(flags, "--worker=a="+a.url, "--worker=b="+b.url)...)
	g.ready(t, clusterHTTPClient(t, nil, nil), "/readyz")
}
