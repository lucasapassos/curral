package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const adminMaxMetrics = 2 << 20

var adminForward = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:([0-9]{1,5}) -> 9090$`)

func (a clusterAdmin) metrics(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := a.command(ctx, "port-forward", "--address=127.0.0.1", "pod/"+a.pod(), ":9090")
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, errors.New("could not start kubectl port-forward")
	}
	defer func() { cancel(); stdout.Close(); cmd.Wait() }()
	s := bufio.NewScanner(stdout)
	if !s.Scan() {
		return nil, errors.New("gateway port-forward unavailable")
	}
	m := adminForward.FindStringSubmatch(s.Text())
	if m == nil {
		return nil, errors.New("unexpected port-forward address")
	}
	transport := &http.Transport{DisableKeepAlives: true}
	client := http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:"+m[1]+"/metrics", nil)
	if err != nil {
		return nil, errors.New("invalid local metrics port")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("gateway metrics unavailable")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, adminMaxMetrics+1))
	if err != nil || resp.StatusCode != 200 || len(data) > adminMaxMetrics {
		return nil, errors.New("invalid gateway metrics response")
	}
	return data, nil
}

// Only consume fixed gauges emitted by the dedicated gateway registry.
// Worker names and all other raw label values stay out of the output.
func adminGauges(data []byte) (map[string]int64, error) {
	values := map[string]int64{}
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) != 2 || !strings.HasPrefix(f[0], "curral_gateway_") {
			continue
		}
		key := strings.TrimPrefix(f[0], "curral_gateway_")
		n, err := strconv.ParseFloat(f[1], 64)
		if err != nil || !(n >= 0 && n < 1<<53) || float64(int64(n)) != n {
			continue
		}
		if _, exists := values[key]; exists {
			return nil, errors.New("duplicate gateway gauge")
		}
		values[key] = int64(n)
	}
	if s.Err() != nil {
		return nil, errors.New("malformed gateway metrics")
	}
	return values, nil
}

func (a clusterAdmin) inspect(ctx context.Context, op string, ready bool) error {
	data, err := a.metrics(ctx)
	if err != nil {
		return err
	}
	v, err := adminGauges(data)
	if err != nil {
		return err
	}
	var output strings.Builder
	var missing bool
	get := func(key string) int64 {
		n, ok := v[key]
		if !ok {
			missing = true
		}
		return n
	}
	healthy := true
	if op != "queries" && op != "queues" && op != "workers" {
		generation, degraded, pending := get("inventory_generation"), get("degraded"), get("uncertain_pending")
		healthy = ready && generation > 0 && degraded == 0 && pending == 0
		fmt.Fprintf(&output, "gateway=%s pod_ready=%t generation=%d degraded=%d uncertain_pending=%d ready_workers=%d capacity=%d\n", a.gateway, ready, generation, degraded, pending, get("ready_workers"), get("capacity"))
	}
	for _, class := range []string{"interactive", "batch"} {
		label := `{class="` + class + `"}`
		switch op {
		case "queries":
			fmt.Fprintf(&output, "class=%s active_reservations=%d\n", class, get("active"+label))
		case "queues":
			fmt.Fprintf(&output, "class=%s queued=%d\n", class, get("queued"+label))
		case "workers":
		default:
			capacity := get("pool_capacity" + label)
			healthy = healthy && capacity > 0
			fmt.Fprintf(&output, "class=%s capacity=%d active_reservations=%d queued=%d\n", class, capacity, get("active"+label), get("queued"+label))
		}
		if op == "workers" || op == "diagnose" {
			for i := 0; i < 1024; i++ {
				worker := fmt.Sprintf("%s-%s-%d", strings.TrimSuffix(a.gateway, "-gateway"), class, i)
				suffix := `{worker="` + worker + `"}`
				if _, ok := v["worker_ready"+suffix]; !ok {
					if i == 0 {
						missing = true
					}
					break
				}
				fmt.Fprintf(&output, "class=%s ordinal=%d ready=%d active_reservations=%d\n", class, i, get("worker_ready"+suffix), get("worker_active"+suffix))
			}
		}
	}
	if missing {
		return errors.New("required gateway gauges missing or invalid")
	}
	fmt.Fprint(a.out, output.String())
	if op == "doctor" && !healthy {
		return errors.New("check pod readiness, inventory, pool capacity and uncertain reservations")
	}
	if op == "diagnose" {
		return a.history(ctx)
	}
	return nil
}
