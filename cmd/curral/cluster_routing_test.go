package main

import (
	"slices"
	"testing"
)

func TestClusterRoutingFlags(t *testing.T) {
	const metrics = "--metrics-listen=127.0.0.1:9991"
	for _, mode := range []string{"off", "shadow", "affinity"} {
		flag := "--routing-mode=" + mode
		base := clusterPoolTestArgs(t, "gateway")
		f, err := parseClusterFlags("gateway", append(slices.Clone(base), metrics, flag))
		if err != nil || f.routingMode != mode {
			t.Fatal(mode, err)
		}
		if _, err = parseClusterFlags("worker", append(clusterPoolTestArgs(t, "worker"), flag)); err == nil {
			t.Fatal("worker took routing option")
		}
		if mode != "off" {
			for _, args := range [][]string{append(base, flag), append(clusterTestArgs(t, "gateway"), metrics, flag)} {
				if _, err := parseClusterFlags("gateway", args); err == nil {
					t.Fatal("accepted incomplete experiment", args)
				}
			}
		}
	}
	for _, mode := range []string{"", "auto", "Affinity"} {
		if _, err := parseClusterFlags("gateway", append(clusterPoolTestArgs(t, "gateway"), metrics, "--routing-mode="+mode)); err == nil {
			t.Fatal("invalid mode accepted", mode)
		}
	}
}
