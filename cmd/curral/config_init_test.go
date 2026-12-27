package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInitDefaultSettings(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := runInit(nil); err != nil {
		t.Fatal(err)
	}
	f, err := parseFlags([]string{"--config", "curral.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	if f.listen != "127.0.0.1:8080" || f.auditLog != "-" || f.agent != "" || f.docsDir != "" {
		t.Fatal("unexpected standalone defaults")
	}
	for _, file := range []string{"addons/documents.yaml", "addons/agent.yaml"} {
		if _, err := os.Stat(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := runInit(nil); err == nil {
		t.Fatal("second init succeeded")
	}
}

func TestInitClusterSettings(t *testing.T) {
	for _, mode := range []string{"gateway", "worker"} {
		dir := filepath.Join(t.TempDir(), mode)
		if err := runInit([]string{"--profile", mode, "--dir", dir}); err != nil {
			t.Fatal(err)
		}
		f, err := parseClusterFlags(mode, []string{"--config", filepath.Join(dir, "curral.yaml")})
		if err != nil {
			t.Fatal(err)
		}
		if f.clusterCA != filepath.Join(dir, "tls", "ca.pem") {
			t.Fatalf("CA path %q", f.clusterCA)
		}
		if mode == "gateway" {
			inv, err := f.readWorkerInventory()
			if err != nil || inv.Workers["a"] != "https://localhost:9441" {
				t.Fatalf("inventory %v, %v", inv, err)
			}
		} else if f.workerID != "a" || f.listen != "127.0.0.1:9441" {
			t.Fatal("worker does not match gateway inventory")
		}
	}
}

func TestInitInvalidArguments(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"--profile", "../standalone"}, {"--dir", ""}, {"unexpected"}, {"--force"}} {
		if err := runInit(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected output %v, %v", entries, err)
	}
}
