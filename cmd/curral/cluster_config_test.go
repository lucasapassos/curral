package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/gateway"
)

func TestGatewayAdmissionFlags(t *testing.T) {
	baseline, err := parseClusterFlags("gateway", clusterTestArgs(t, "gateway"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(baseline.admission, gateway.Admission{}) || len(baseline.interactivePrincipals) != 0 ||
		baseline.workerFile != "" || baseline.gatewayMetricsListen != "" {
		t.Fatal("M3 settings should be off by default")
	}
	args := append(clusterTestArgs(t, "gateway"),
		"--interactive-principal=basic:dashboard", "--interactive-principal=api_key:portal",
		"--interactive-slots=1", "--batch-slots=2", "--queue-per-class=8", "--queue-per-identity=4",
		"--max-active-per-identity=3", "--queue-timeout=50ms", "--metrics-listen=[::1]:9900")
	f, err := parseClusterFlags("gateway", args)
	if err != nil {
		t.Fatal(err)
	}
	want := gateway.Admission{
		InteractiveSlots: 1, BatchSlots: 2, QueuePerClass: 8, QueuePerIdentity: 4,
		MaxPerIdentity: 3, QueueTimeout: 50 * time.Millisecond,
	}
	if !reflect.DeepEqual(f.admission, want) || !slices.Equal(f.interactivePrincipals, []string{"basic:dashboard", "api_key:portal"}) ||
		f.gatewayMetricsListen != "[::1]:9900" || f.queueTimeout != 0 {
		t.Fatalf("unexpected gateway settings: %+v", f)
	}
	revision := func(f *clusterFlags) string {
		t.Helper()
		hash, err := clusterRevision(f, "build", nil, "", &config.Users{}, nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	if revision(baseline) != revision(f) {
		t.Fatal("gateway admission settings changed the cluster agreement hash")
	}
}

func TestGatewayInvalidAdmissionFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing method", []string{"--interactive-principal=dashboard"}},
		{"unsupported method", []string{"--interactive-principal=jwt:dashboard"}},
		{"missing name", []string{"--interactive-principal=basic:"}},
		{"leading space", []string{"--interactive-principal=api_key: portal"}},
		{"control character", []string{"--interactive-principal=basic:dash\nboard"}},
		{"duplicate principal", []string{"--interactive-principal=basic:dashboard", "--interactive-principal=basic:dashboard"}},
		{"missing principal", []string{"--interactive-slots=1"}},
		{"negative interactive slots", []string{"--interactive-slots=-1"}},
		{"negative batch slots", []string{"--batch-slots=-1"}},
		{"negative active limit", []string{"--max-active-per-identity=-1"}},
		{"negative queue class", []string{"--queue-per-class=-1"}},
		{"negative queue identity", []string{"--queue-per-identity=-1"}},
		{"negative queue timeout", []string{"--queue-timeout=-1ns"}},
		{"missing queue class", []string{"--queue-per-identity=1", "--queue-timeout=1s"}},
		{"missing queue identity", []string{"--queue-per-class=1", "--queue-timeout=1s"}},
		{"missing queue timeout", []string{"--queue-per-class=1", "--queue-per-identity=1"}},
		{"identity exceeds class", []string{"--queue-per-class=1", "--queue-per-identity=2", "--queue-timeout=1s"}},
		{"metrics hostname", []string{"--metrics-listen=localhost:9000"}},
		{"metrics wildcard", []string{"--metrics-listen=0.0.0.0:9000"}},
		{"metrics public", []string{"--metrics-listen=[2001:db8::1]:9000"}},
		{"metrics service name", []string{"--metrics-listen=127.0.0.1:http"}},
		{"metrics missing port", []string{"--metrics-listen=127.0.0.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseClusterFlags("gateway", append(clusterTestArgs(t, "gateway"), tc.args...)); err == nil {
				t.Fatal("accepted invalid gateway settings")
			}
		})
	}
	for _, flag := range []string{"interactive-principal=basic:user", "interactive-slots=1", "batch-slots=1", "queue-per-class=1",
		"queue-per-identity=1", "max-active-per-identity=1", "queue-timeout=1s", "metrics-listen=127.0.0.1:9000", "worker-file=inventory.json"} {
		t.Run("worker/"+flag, func(t *testing.T) {
			if _, err := parseClusterFlags("worker", append(clusterTestArgs(t, "worker"), "--"+flag)); err == nil {
				t.Fatal("worker accepted a gateway-only flag")
			}
		})
	}
}

func TestGatewayWorkerFileFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workers.json")
	auditPath := filepath.Join(dir, "audit.jsonl")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := clusterTestArgs(t, "gateway")
	args := append(slices.Clone(base[:len(base)-2]), "--worker-file="+path, "--audit-log="+auditPath)
	if _, err := parseClusterFlags("gateway", args); err == nil {
		t.Fatal("accepted a missing worker inventory")
	}
	write(path, `{"generation":1,"workers":["a=https://LOCALHOST:09441","b=https://localhost:9442"]}`)
	f, err := parseClusterFlags("gateway", args)
	if err != nil || f.workerFile != path || f.workerOrigins != nil {
		t.Fatalf("expected dynamic inventory configuration, got %v, %v", f, err)
	}
	first, err := readWorkerInventory(path, auditPath)
	if err != nil || first.Generation != 1 || !maps.Equal(first.Workers, map[string]string{
		"a": "https://localhost:9441", "b": "https://localhost:9442",
	}) {
		t.Fatalf("first inventory = %v, %v", first, err)
	}
	if _, err := parseClusterFlags("gateway", append(base, "--worker-file="+path)); err == nil {
		t.Fatal("accepted static and dynamic worker configuration together")
	}
	if _, err := parseClusterFlags("gateway", append(base, "--worker-file=")); err == nil {
		t.Fatal("accepted an empty worker file path")
	}
	if _, err := parseClusterFlags("gateway", append(slices.Clone(args), "--audit-log="+path)); err == nil {
		t.Fatal("accepted the worker file as audit output")
	}
	if err := os.Link(path, auditPath); err != nil {
		t.Fatal(err)
	}
	if _, err := parseClusterFlags("gateway", args); err == nil {
		t.Fatal("accepted an audit hard link to the worker inventory")
	}
	replacement := filepath.Join(dir, "next.json")
	write(replacement, `{"workers":[],"generation":2}`)
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	next, err := readWorkerInventory(path, auditPath)
	if err != nil || next.Generation != 2 || next.Workers == nil || len(next.Workers) != 0 {
		t.Fatalf("draining inventory = %v, %v", next, err)
	}
	write(path, strings.Repeat(" ", maxWorkerInventoryBytes+1))
	if _, err := readWorkerInventory(path, auditPath); err == nil {
		t.Fatal("accepted an oversized worker inventory file")
	}
}

func TestDecodeInvalidWorkerInventory(t *testing.T) {
	for _, body := range []string{
		`[]`, `null`, `{}`, `{"generation":1}`, `{"workers":[]}`,
		`{"generation":0,"workers":[]}`, `{"generation":-1,"workers":[]}`, `{"generation":1.0,"workers":[]}`,
		`{"generation":"1","workers":[]}`, `{"generation":null,"workers":[]}`, `{"generation":18446744073709551616,"workers":[]}`,
		`{"generation":1,"workers":null}`, `{"generation":1,"workers":[null]}`, `{"generation":1,"workers":{}}`,
		`{"generation":1,"Generation":2,"workers":[]}`, `{"generation":1,"\u0067eneration":2,"workers":[]}`,
		`{"generation":1,"workers":[],"workers":[]}`, `{"generation":1,"workers":[],"other":1}`,
		`{"generation":1,"workers":[]} {}`, `{"generation":1,"workers":["bad"]}`,
		`{"generation":1,"workers":["a=https://localhost:9000","a=https://localhost:9001"]}`,
		`{"generation":1,"workers":["a=https://localhost:9000","b=https://LOCALHOST:09000"]}`,
		`{"generation":1,"workers":["a=https://localhost:9000/path"]}`,
		`{"generation":1,"workers":["a=https://user@localhost:9000"]}`,
		`{"generation":1,"workers":["a=https://127.0.0.1:9000"]}`,
	} {
		if _, err := decodeWorkerInventory([]byte(body)); err == nil {
			t.Errorf("accepted invalid inventory %s", body)
		}
	}
	var body strings.Builder
	body.WriteString(`{"generation":1,"workers":[`)
	for i := range maxWorkerInventoryCount {
		fmt.Fprintf(&body, `"worker-%d=https://localhost:%d",`, i, 9000+i)
	}
	body.WriteString(`"extra=https://localhost:8000"]}`)
	if _, err := decodeWorkerInventory([]byte(body.String())); err == nil {
		t.Fatal("accepted too many worker inventory entries")
	}
}
