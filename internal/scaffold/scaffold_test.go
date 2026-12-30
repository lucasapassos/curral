package scaffold

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/policy"
)

func TestProfileInputs(t *testing.T) {
	passwords := map[string]bool{}
	for _, profile := range []string{"standalone", "gateway", "worker", "kubernetes"} {
		t.Run(profile, func(t *testing.T) {
			dir := t.TempDir()
			if err := Init(dir, profile); err != nil {
				t.Fatal(err)
			}
			base := dir
			files := []string{"policies/policy.rego", "policies/roles.yaml"}
			queries := policy.Queries{Allow: "data.curral.allow"}
			if profile == "kubernetes" {
				if _, err := os.Stat(filepath.Join(dir, "values.yaml")); err != nil {
					t.Fatal(err)
				}
				base = filepath.Join(dir, "config")
				files = []string{"policy.rego", "pools.rego"}
				queries.Pool = "data.curral.pool"
				queries.Limits = "data.curral.limits"
			}
			cat, err := config.LoadCatalog(filepath.Join(base, "catalog.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if profile == "standalone" {
				if cat.Databases[0].Path != ":memory:" || len(cat.InitSQL) == 0 {
					t.Fatal("missing in-memory fixture")
				}
			} else if !cat.Databases[0].ReadOnly() || len(cat.InitSQL) != 0 {
				t.Fatal("expected immutable snapshot")
			}
			u, err := config.LoadUsers(filepath.Join(base, "users.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			passPath := filepath.Join(dir, ".credentials", "reader.password")
			if profile == "worker" {
				if _, err := os.Stat(passPath); !os.IsNotExist(err) || len(u.Users) != 0 {
					t.Fatal("worker should use gateway credentials")
				}
			} else {
				data, err := os.ReadFile(passPath)
				if err != nil {
					t.Fatal(err)
				}
				pass := strings.TrimSpace(string(data))
				if len(pass) < 20 || passwords[pass] {
					t.Fatal("weak or reused password")
				}
				passwords[pass] = true
				principal := auth.New(u, 0).Authenticate("reader", pass)
				if principal == nil || len(u.Users) != 1 || !slices.Equal(principal.Roles, []string{"reader"}) {
					t.Fatal("expected one reader")
				}
				if runtime.GOOS != "windows" {
					info, err := os.Stat(passPath)
					if err != nil || info.Mode().Perm()&0077 != 0 {
						t.Fatal("password file must be private")
					}
				}
			}
			for i, file := range files {
				files[i] = filepath.Join(base, file)
			}
			p, err := policy.LoadQueries(t.Context(), files, queries)
			if err != nil {
				t.Fatal(err)
			}
			in := map[string]any{"roles": []string{"reader"}, "statement_type": "SELECT", "resolved": true, "hidden_remote_scans": 0, "targets": []string{}, "functions": []string{}, "tables": []string{"sales.main.orders"}}
			if ok, err := p.Allow(t.Context(), in); err != nil || !ok {
				t.Fatalf("sample read rejected, %v", err)
			}
			if profile == "kubernetes" {
				if pool, err := p.Pool(t.Context(), in); err != nil || pool != "interactive" {
					t.Fatalf("pool %q, %v", pool, err)
				}
				if limits, err := p.Limits(t.Context(), in); err != nil || limits.MaxConcurrency != 1 {
					t.Fatalf("limits %v, %v", limits, err)
				}
			}
			for field, value := range map[string]any{"roles": []string{"other"}, "statement_type": "DELETE", "resolved": false, "tables": []string{"sales.main.secret"}, "functions": []string{"read_csv"}, "targets": []string{"sales.main.orders"}, "hidden_remote_scans": 1} {
				old := in[field]
				in[field] = value
				if ok, err := p.Allow(t.Context(), in); ok || err != nil {
					t.Fatalf("expected denial for %s, %v", field, err)
				}
				in[field] = old
			}
		})
	}
}

func TestConflictBeforeWrite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "users.yaml")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Init(dir, "standalone"); err == nil {
		t.Fatal("accepted existing file")
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "original" {
		t.Fatal("changed existing file")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("partial output")
	}
}

func TestRejectSymlink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "policies")); err != nil {
		t.Skip(err)
	}
	if err := Init(dir, "worker"); err == nil {
		t.Fatal("accepted symlink")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatal("wrote through symlink")
	}
}
