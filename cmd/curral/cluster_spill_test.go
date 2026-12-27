package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
)

func TestClusterSpillHTTPFSFlagsAndRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), spillHTTPFSFilename)
	digest := clusterSHA256([]byte("httpfs bytes"))
	for _, mode := range []string{"gateway", "worker"} {
		t.Run(mode, func(t *testing.T) {
			f, err := parseClusterFlags(mode, append(clusterTestArgs(t, mode), "--spill-httpfs="+path, "--spill-httpfs-sha256="+digest))
			if err != nil || f.spillHTTPFS != path || f.spillHTTPFSSHA256 != digest {
				t.Fatalf("spill HTTPFS options = %v, %v", f, err)
			}
			for _, args := range [][]string{
				{"--spill-httpfs=" + path},
				{"--spill-httpfs-sha256=" + digest},
				{"--spill-httpfs="},
				{"--spill-httpfs-sha256="},
				{"--spill-httpfs=" + spillHTTPFSFilename, "--spill-httpfs-sha256=" + digest},
				{"--spill-httpfs=" + filepath.Join(filepath.Dir(path), "other.duckdb_extension"), "--spill-httpfs-sha256=" + digest},
				{"--spill-httpfs=https://localhost/" + spillHTTPFSFilename, "--spill-httpfs-sha256=" + digest},
				{"--spill-httpfs=" + path, "--spill-httpfs-sha256=" + strings.ToUpper(digest)},
				{"--spill-httpfs=" + path, "--spill-httpfs-sha256=" + strings.Repeat("g", 64)},
				{"--spill-httpfs=" + path, "--spill-httpfs-sha256=" + digest[:63]},
			} {
				if _, err := parseClusterFlags(mode, append(clusterTestArgs(t, mode), args...)); err == nil {
					t.Errorf("accepted invalid spill extension flags %q", args)
				}
			}
		})
	}
	revision := func(mode, path, digest string) string {
		t.Helper()
		args := clusterTestArgs(t, mode)
		if path != "" {
			args = append(args, "--spill-httpfs="+path, "--spill-httpfs-sha256="+digest)
		}
		f, err := parseClusterFlags(mode, args)
		if err != nil {
			t.Fatal(err)
		}
		value, err := clusterRevision(f, "build", nil, "", &config.Users{}, nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	otherPath := filepath.Join(t.TempDir(), spillHTTPFSFilename)
	configured := revision("gateway", path, digest)
	if configured != revision("worker", otherPath, digest) {
		t.Fatal("cluster revision depends on the process mode or local spill extension path")
	}
	if configured == revision("worker", otherPath, strings.Repeat("a", 64)) || configured == revision("worker", "", "") {
		t.Fatal("cluster revision ignored the configured spill extension digest")
	}
}

func TestStageClusterSpillHTTPFS(t *testing.T) {
	path := filepath.Join(t.TempDir(), spillHTTPFSFilename)
	data := []byte("verified extension bytes")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	f := &clusterFlags{serveFlags: &serveFlags{auditLog: filepath.Join(t.TempDir(), "audit.jsonl")},
		spillHTTPFS: path, spillHTTPFSSHA256: clusterSHA256(data)}
	staged, err := stageClusterSpillHTTPFS(t.Context(), f, workDir)
	if err != nil || staged != filepath.Join(workDir, spillHTTPFSFilename) {
		t.Fatalf("stage returned %q, %v", staged, err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(staged)
	if err != nil || string(got) != string(data) {
		t.Fatalf("staged copy = %q, %v", got, err)
	}
	if info, err := os.Stat(staged); err != nil {
		t.Fatal(err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("staged permissions = %o", info.Mode().Perm())
	}
}

func TestStageClusterSpillHTTPFSBadFiles(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
	}{
		{"missing", ""},
		{"directory", "regular"},
		{"empty", "nonempty"},
		{"oversized", "128 MiB"},
		{"mismatch", "digest does not match"},
		{"audit alias", "audit output overlaps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path, auditPath := filepath.Join(dir, spillHTTPFSFilename), filepath.Join(dir, "audit.jsonl")
			data := []byte("extension bytes")
			digest := clusterSHA256(data)
			switch tc.name {
			case "directory":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "empty", "oversized", "mismatch", "audit alias":
				if tc.name == "empty" {
					data = nil
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				if tc.name == "oversized" {
					if err := os.Truncate(path, maxSpillHTTPFSBytes+1); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "mismatch" {
					digest = strings.Repeat("a", 64)
				}
				if tc.name == "audit alias" {
					if err := os.Link(path, auditPath); err != nil {
						t.Fatal(err)
					}
				}
			}
			workDir := t.TempDir()
			f := &clusterFlags{serveFlags: &serveFlags{auditLog: auditPath}, spillHTTPFS: path, spillHTTPFSSHA256: digest}
			staged, err := stageClusterSpillHTTPFS(t.Context(), f, workDir)
			if err == nil || staged != "" || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("staging returned %q, %v", staged, err)
			}
			if tc.name == "missing" && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing extension returned %v", err)
			}
			if entries, err := os.ReadDir(workDir); err != nil || len(entries) != 0 {
				t.Fatalf("failed staging left work directory entries %v, %v", entries, err)
			}
		})
	}
}
