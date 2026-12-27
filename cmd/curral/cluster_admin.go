package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const adminUsage = `curral cluster status|doctor|diagnose|workers|queries|queues|history --context NAME --namespace NS [--gateway curral-0-gateway]
curral cluster scale --context NAME --namespace NS --gateway SET --class interactive|batch --replicas N|auto [--apply]
curral cluster drain --context NAME --namespace NS --gateway SET --class interactive|batch [--apply]
Reads default to curral-0-gateway. Use curral-1-gateway for the second shard.
Scale and drain preview an asynchronous operator request unless --apply is set.
`

type clusterAdmin struct {
	kubeContext, namespace, gateway, class, replicas string
	apply                                            bool
	out                                              io.Writer
}

func runClusterAdmin(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(adminUsage)
	}
	a := clusterAdmin{out: out}
	op := args[0]
	fs := flag.NewFlagSet("cluster", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&a.kubeContext, "context", "", "")
	fs.StringVar(&a.namespace, "namespace", "", "")
	fs.StringVar(&a.gateway, "gateway", "", "")
	switch op {
	case "help", "-h", "--help":
		fmt.Fprint(out, adminUsage)
		return nil
	case "scale", "drain":
		fs.StringVar(&a.class, "class", "", "")
		fs.BoolVar(&a.apply, "apply", false, "")
		if op == "scale" {
			fs.StringVar(&a.replicas, "replicas", "", "")
		}
	case "status", "doctor", "diagnose", "workers", "queries", "queues", "history":
		a.gateway = "curral-0-gateway"
	default:
		return errors.New(adminUsage)
	}
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, adminUsage)
		return nil
	} else if err != nil || fs.NArg() != 0 {
		return errors.New(adminUsage)
	}
	if strings.TrimSpace(a.kubeContext) == "" || strings.HasPrefix(a.kubeContext, "-") || strings.ContainsAny(a.kubeContext, "\x00\r\n") || len(a.namespace) > 63 || !regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`).MatchString(a.namespace) {
		return errors.New("explicit --context and valid --namespace required")
	}
	if a.gateway != "curral-0-gateway" && a.gateway != "curral-1-gateway" {
		return errors.New("specify --gateway curral-0-gateway or curral-1-gateway")
	}
	if op == "scale" || op == "drain" {
		if a.class != "interactive" && a.class != "batch" {
			return errors.New("specify --class interactive or batch")
		}
		if op == "drain" {
			a.replicas = "drain"
		} else if a.replicas != "auto" {
			n, err := strconv.Atoi(a.replicas)
			if err != nil || n < 1 || n > 1024 || strconv.Itoa(n) != a.replicas {
				return errors.New("specify --replicas auto or a positive pool size up to 1024")
			}
		}
	}
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	ready, err := a.verify(ctx)
	if err != nil {
		return err
	}
	switch op {
	case "history":
		return a.history(ctx)
	case "scale", "drain":
		return a.request(ctx)
	default:
		return a.inspect(ctx, op, ready)
	}
}

func (a clusterAdmin) pod() string { return a.gateway + "-0" }
func (a clusterAdmin) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--context", a.kubeContext, "--namespace", a.namespace}, args...)...)
	cmd.WaitDelay = time.Second
	return cmd
}

type adminBuffer struct{ buf bytes.Buffer }

func (b *adminBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 2<<20 {
		return 0, errors.New("response too large")
	}
	return b.buf.Write(p)
}

func (a clusterAdmin) read(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := a.command(ctx, args...)
	var output adminBuffer
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("kubectl timed out or interrupted")
		}
		return nil, errors.New("kubectl failed, check context, namespace and permissions")
	}
	return output.buf.Bytes(), nil
}

func (a clusterAdmin) verify(ctx context.Context) (bool, error) {
	data, err := a.read(ctx, "get", "pod", a.pod(), "-o", "json")
	if err != nil {
		return false, err
	}
	var p struct {
		Kind     string
		Metadata struct {
			Name, Namespace   string
			Labels            map[string]string
			DeletionTimestamp *string
			OwnerReferences   []struct {
				Kind, Name string
				Controller bool
			}
		}
		Spec   struct{ Containers []struct{ Name string } }
		Status struct {
			Conditions []struct{ Type, Status string }
		}
	}
	m := &p.Metadata
	if json.Unmarshal(data, &p) != nil || p.Kind != "Pod" || m.Name != a.pod() || m.Namespace != a.namespace || m.DeletionTimestamp != nil || m.Labels["app"] != a.gateway || m.Labels["curral-role"] != "gateway" {
		return false, errors.New("gateway pod identity mismatch or terminating")
	}
	var owned, gateway, operator bool
	for _, r := range m.OwnerReferences {
		if r.Controller && r.Kind == "StatefulSet" && r.Name == a.gateway {
			owned = true
		}
	}
	for _, c := range p.Spec.Containers {
		gateway = gateway || c.Name == "gateway"
		operator = operator || c.Name == "operator"
	}
	if !owned || !gateway || !operator {
		return false, errors.New("expected gateway StatefulSet and operator sidecar")
	}
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True", nil
		}
	}
	return false, nil
}

func (a clusterAdmin) history(ctx context.Context) error {
	data, err := a.read(ctx, "logs", a.pod(), "-c", "operator", "--tail=100", "--limit-bytes=262144")
	if err != nil {
		return err
	}
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(nil, 262144)
	count := 0
	for s.Scan() {
		var e struct {
			Event, Pool, Action string
			Replicas            *int
			Generation          *uint64
		}
		if json.Unmarshal(s.Bytes(), &e) != nil {
			continue
		}
		line := "event=" + e.Event
		switch e.Event {
		case "ready", "scale", "decision", "invalid_override":
			if e.Pool != "interactive" && e.Pool != "batch" {
				continue
			}
			line += " class=" + e.Pool
			if e.Event == "decision" {
				if e.Action != "grow" && e.Action != "shrink" {
					continue
				}
				line += " action=" + e.Action
			}
			if e.Replicas != nil && *e.Replicas >= 1 && *e.Replicas <= 1024 {
				line += fmt.Sprintf(" replicas=%d", *e.Replicas)
			}
		case "inventory", "reconcile_failed", "reconciliation_pending":
		default:
			continue
		}
		if e.Generation != nil {
			line += fmt.Sprintf(" generation=%d", *e.Generation)
		}
		fmt.Fprintln(a.out, line)
		count++
	}
	if count == 0 {
		fmt.Fprintln(a.out, "no recognized operator events")
	}
	return s.Err()
}
