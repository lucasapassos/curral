//go:build !windows

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const adminFakeKubectl = `#!/bin/sh
set -eu
echo "$5" >> "$CALLS"
echo 'PRIVATE' >&2
[ "$1" = --context ] && [ "$2" = 'lab $(false)' ] && [ "$3" = --namespace ] && [ "$4" = demo ] || exit 3
shift 4
case "$1" in
 get)
 [ "$*" = "get pod curral-0-gateway-0 -o json" ] || exit 4
 printf '%s\n' "$POD"
 ;;
 port-forward)
 [ "$*" = "port-forward --address=127.0.0.1 pod/curral-0-gateway-0 :9090" ] || exit 5
 echo "Forwarding from 127.0.0.1:$PORT -> 9090"
 exec sleep 30
 ;;
 logs)
 [ "$*" = "logs curral-0-gateway-0 -c operator --tail=100 --limit-bytes=262144" ] || exit 6
 echo '{"event":"scale","pool":"batch","replicas":2,"user":"PRIVATE","sql":"PRIVATE"}'
 echo '{"event":"decision","pool":"batch","action":"PRIVATE"}'
 echo '{"event":"reconcile_failed","error":"PRIVATE"}'
 echo '{"event":"PRIVATE"}'
 ;;
 exec)
 [ "$1 $2 $3 $4 $5 $6 $7 $8" = "exec curral-0-gateway-0 -c operator -- python3 -IB -c" ] || exit 7
 [ "$9" = "$SCRIPT" ] || exit 8
 shift 9
 if [ -n "$LOCAL_REQUEST" ]; then
   exec python3 -IB -c "$LOCAL_REQUEST" "$@"
 fi
 [ "$*" = "$EXPECTED" ] || exit 9
 echo "$RESULT"
 ;;
 *) exit 10 ;;
esac
`
const adminFakePod = `{"kind":"Pod","metadata":{"name":"curral-0-gateway-0","namespace":"demo","labels":{"app":"curral-0-gateway","curral-role":"gateway"},"ownerReferences":[{"kind":"StatefulSet","name":"curral-0-gateway","controller":true}]},"spec":{"containers":[{"name":"gateway"},{"name":"operator"}]},"status":{"conditions":[{"type":"Ready","status":"True"}]}}`

func installAdminFake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(adminFakeKubectl), 0700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("CALLS", calls)
	t.Setenv("POD", adminFakePod)
	t.Setenv("SCRIPT", adminRequestScript)
	t.Setenv("LOCAL_REQUEST", "")
	return calls
}

func adminRunFake(t *testing.T, op string, extra ...string) (string, error) {
	t.Helper()
	args := append([]string{op, "--context", "lab $(false)", "--namespace", "demo"}, extra...)
	var b bytes.Buffer
	err := runClusterAdmin(args, &b)
	if strings.Contains(b.String()+fmt.Sprint(err), "PRIVATE") {
		t.Fatal("raw kubectl data leaked")
	}
	return b.String(), err
}

func TestClusterAdminReads(t *testing.T) {
	installAdminFake(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `curral_gateway_ready_workers 2
curral_gateway_capacity 2
curral_gateway_degraded 0
curral_gateway_inventory_generation 3
curral_gateway_uncertain_pending 0
curral_gateway_active{class="PRIVATE"} 99
`)
		for _, class := range []string{"interactive", "batch"} {
			fmt.Fprintf(w, "curral_gateway_active{class=%q} 1\ncurral_gateway_queued{class=%q} 2\ncurral_gateway_pool_capacity{class=%q} 1\n", class, class, class)
			worker := "curral-0-" + class + "-0"
			fmt.Fprintf(w, "curral_gateway_worker_ready{worker=%q} 1\ncurral_gateway_worker_active{worker=%q} 1\n", worker, worker)
		}
	}))
	defer server.Close()
	t.Setenv("PORT", strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
	for op, want := range map[string]string{"status": "generation=3", "workers": "ordinal=0 ready=1", "doctor": "pod_ready=true", "diagnose": "event=reconcile_failed", "queries": "active_reservations=1", "queues": "queued=2", "history": "event=scale class=batch replicas=2"} {
		got, err := adminRunFake(t, op)
		if err != nil || !strings.Contains(got, want) {
			t.Errorf("%s: %q %v", op, got, err)
		}
		if op == "queries" && got != "class=interactive active_reservations=1\nclass=batch active_reservations=1\n" {
			t.Errorf("queries: %q", got)
		}
	}
	t.Setenv("POD", strings.Replace(adminFakePod, "True", "False", 1))
	if _, err := adminRunFake(t, "doctor"); err == nil {
		t.Error("unready pod passed doctor")
	}
}

func TestClusterAdminRefusesUnsafeTargets(t *testing.T) {
	calls := installAdminFake(t)
	t.Setenv("CURRAL_CONTEXT", "lab")
	t.Setenv("CURRAL_NAMESPACE", "demo")
	for _, args := range []string{"status --namespace demo", "status --context lab", "status --context lab --namespace demo --apply", "scale --context lab --namespace demo --class batch --replicas 2 --apply", "drain --context lab --namespace demo --gateway curral-0-gateway --class PRIVATE", "scale --context lab --namespace demo --gateway curral-0-gateway --class interactive --replicas 0"} {
		var b bytes.Buffer
		if err := runClusterAdmin(strings.Fields(args), &b); err == nil || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("unsafe arguments accepted or printed: %s", args)
		}
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatal("unexpected kubectl call")
	}
	t.Setenv("POD", strings.Replace(adminFakePod, "demo", "PRIVATE", 1))
	if _, err := adminRunFake(t, "drain", "--gateway", "curral-0-gateway", "--class", "batch", "--apply"); err == nil {
		t.Fatal("wrong namespace accepted")
	}
	if data, err := os.ReadFile(calls); err != nil || string(data) != "get\n" {
		t.Fatal("identity check did not stop exec")
	}
}

func TestClusterAdminRequests(t *testing.T) {
	installAdminFake(t)
	t.Setenv("CURRAL_APPLY", "true")
	for _, tc := range []struct{ op, flags, expected, result, want string }{
		{"scale", "--replicas 3", "3 plan", `{"size":2,"current":0,"target":3,"floor":1,"maximum":3}`, "preview only"},
		{"scale", "--replicas auto --apply", "auto apply", `{"size":2,"current":2,"target":0,"floor":1,"maximum":3}`, "target=auto"},
		{"drain", "--apply", "drain apply", `{"size":2,"current":0,"target":1,"floor":1,"maximum":3}`, "request recorded"},
		{"drain", "", "drain plan", `{"error":"bounds"}`, ""},
		{"scale", "--replicas 4 --apply", "4 apply", `{"error":"bounds"}`, ""},
		{"drain", "--apply", "drain apply", `{"error":"pending"}`, ""},
	} {
		t.Setenv("EXPECTED", "demo curral-0 batch "+tc.expected)
		t.Setenv("RESULT", tc.result)
		got, err := adminRunFake(t, tc.op, append([]string{"--gateway", "curral-0-gateway", "--class", "batch"}, strings.Fields(tc.flags)...)...)
		if tc.want == "" {
			if err == nil || got != "" {
				t.Errorf("unexpected success %s", got)
			}
			continue
		}
		if err != nil || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q %v", tc.expected, got, err)
		}
	}
}

func TestClusterAdminRecoverInvalidOverride(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("operator fixture requires python3")
	}
	installAdminFake(t)
	root := t.TempDir()
	deploy, err := filepath.Abs("../../deploy")
	if err != nil {
		t.Fatal(err)
	}
	// Run the actual operator reader against a private inventory. Redirect
	// only the container paths, keeping the script's validation and writes.
	script := strings.NewReplacer(
		`sys.path.insert(0, "/app")`, `sys.path[:0] = [os.environ["DEPLOY"] + "/kubernetes", os.environ["DEPLOY"] + "/scale"]`,
		`Path("/inventory")`, `Path(os.environ["FIXTURE"])`,
	).Replace(adminRequestScript)
	if strings.Contains(script, "/inventory") || strings.Contains(script, "/app") {
		t.Fatal("operator paths were not redirected")
	}
	t.Setenv("LOCAL_REQUEST", script)
	t.Setenv("DEPLOY", deploy)
	t.Setenv("FIXTURE", root)
	t.Setenv("ADMIN_REQUESTS", "v1")
	t.Setenv("HOLD", "false")
	t.Setenv("NAMESPACE", "demo")
	t.Setenv("CLUSTER_DOMAIN", "cluster.local")
	t.Setenv("POOLS", `{"interactive":{"workers":["curral-0-interactive-0"],"min":1,"warm":0,"max":1,"slots":1},"batch":{"workers":["curral-0-batch-0"],"min":1,"warm":0,"max":1,"slots":1}}`)
	inventory := `{"generation":1,"workers":["curral-0-batch-0=https://curral-0-batch-0.curral-0-batch.demo.svc.cluster.local:9443","curral-0-interactive-0=https://curral-0-interactive-0.curral-0-interactive.demo.svc.cluster.local:9443"]}`
	if err := os.WriteFile(filepath.Join(root, "workers.json"), []byte(inventory), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(op string, args ...string) (string, error) {
		return adminRunFake(t, op, append([]string{"--gateway", "curral-0-gateway", "--class", "batch"}, args...)...)
	}
	path := filepath.Join(root, "batch.desired")
	for _, raw := range []string{"", "2", strings.Repeat("PRIVATE", 4096)} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"drain", "scale"} {
			args := []string{"--apply"}
			if op == "scale" {
				args = append(args, "--replicas", "1")
			}
			if _, err := run(op, args...); err == nil || !strings.Contains(err.Error(), "previous_target=invalid") {
				t.Fatalf("%s did not reject invalid override: %v", op, err)
			}
		}
		for _, apply := range []bool{false, true} {
			args := []string{"--replicas", "auto"}
			if apply {
				args = append(args, "--apply")
			}
			got, err := run("scale", args...)
			if err != nil || !strings.Contains(got, "previous_target=invalid target=auto") {
				t.Fatalf("auto: %q %v", got, err)
			}
			if !apply {
				if b, err := os.ReadFile(path); err != nil || string(b) != raw {
					t.Fatal("preview changed override")
				}
			} else if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatal("override survived recovery")
			}
		}
	}
	if err := os.Symlink("workers.json", path); err != nil {
		t.Fatal(err)
	}
	if _, err := run("scale", "--replicas", "auto", "--apply"); err == nil {
		t.Fatal("accepted symlink")
	}
	if dest, err := os.Readlink(path); err != nil || dest != "workers.json" {
		t.Fatal("symlink changed")
	}
}
