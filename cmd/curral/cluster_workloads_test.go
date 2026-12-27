package main

import (
	"slices"
	"testing"
)

func TestGatewayWorkloadFlags(t *testing.T) {
	zero, err := parseClusterFlags("gateway", append(clusterTestArgs(t, "gateway"), "--agent-slots=0"))
	if err != nil || !zero.admission.Workloads {
		t.Fatalf("explicit zero did not select workload classes: %v", err)
	}
	args := append(clusterTestArgs(t, "gateway"), "--dashboard-slots=2", "--etl-slots=1", "--agent-slots=0",
		"--dashboard-principal=basic:reader", "--dashboard-principal=api_key:bi", "--etl-principal=api_key:loader", "--agent-principal=api_key:reader")
	f, err := parseClusterFlags("gateway", args)
	if err != nil {
		t.Fatal(err)
	}
	w := f.workloadPrincipals()
	if !f.admission.Workloads || f.admission.DashboardSlots != 2 || f.admission.ETLSlots != 1 || f.admission.AgentSlots != 0 ||
		!slices.Equal(w.Dashboard, []string{"basic:reader", "api_key:bi"}) || !slices.Equal(w.ETL, []string{"api_key:loader"}) || !slices.Equal(w.Agent, []string{"api_key:reader"}) {
		t.Fatal("incorrect workload settings")
	}
	for _, extra := range []string{
		"--agent-principal=api_key:bi", "--etl-principal=api_key:loader", "--agent-principal=jwt:abc",
		"--agent-principal=basic:a:b", "--agent-principal=basic: a", "--interactive-principal=basic:user",
		"--batch-slots=0", "--interactive-slots=0",
	} {
		if _, err := parseClusterFlags("gateway", append(args, extra)); err == nil {
			t.Errorf("accepted %s", extra)
		}
	}
	for _, flag := range []string{"--agent-slots=1", "--dashboard-slots=-1", "--etl-slots=-1"} {
		if _, err := parseClusterFlags("gateway", append(clusterTestArgs(t, "gateway"), flag)); err == nil {
			t.Errorf("accepted %s", flag)
		}
	}
	if _, err := parseClusterFlags("gateway", append(clusterPoolTestArgs(t, "gateway"), "--agent-slots=0")); err == nil {
		t.Fatal("accepted pools with workload flags")
	}
	if _, err := parseClusterFlags("worker", append(clusterTestArgs(t, "worker"), "--agent-slots=0")); err == nil {
		t.Fatal("accepted workload flags on worker")
	}
}
