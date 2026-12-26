package engine

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/config"
)

func TestOpenWarnsOnLocalDynamicSQLDefinitions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.duckdb")
	seed(t, path,
		`CREATE VIEW dynamic_view AS SELECT * FROM query('SELECT 123')`,
		`CREATE MACRO dynamic_macro() AS TABLE SELECT * FROM query('SELECT 123')`,
		`CREATE VIEW plain_view AS SELECT 'query(' AS label`,
	)
	var logs bytes.Buffer
	cat := &config.Catalog{Default: "localdb", Databases: []config.Database{{Name: "localdb", Path: path}}}
	e, err := Open(t.Context(), cat, Options{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	output := logs.String()
	for _, want := range []string{"database=localdb", "name=dynamic_view", "name=dynamic_macro", "function=query"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in %q", want, output)
		}
	}
	for _, unexpected := range []string{"name=plain_view", "SELECT 123"} {
		if strings.Contains(output, unexpected) {
			t.Errorf("unexpected %q in %q", unexpected, output)
		}
	}
}

func TestOpenWarnsBeforeMountingRemoteCatalogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.duckdb")
	seed(t, path, `CREATE VIEW dynamic_view AS SELECT * FROM query('SELECT 1')`)
	var logs bytes.Buffer
	cat := &config.Catalog{
		Default:  "localdb",
		Settings: map[string]any{"autoinstall_known_extensions": false, "autoload_known_extensions": false},
		Databases: []config.Database{
			{Name: "remote", Options: map[string]any{"TYPE": "curral_missing_test_catalog"}},
			{Name: "localdb", Path: path},
		},
	}
	e, err := Open(t.Context(), cat, Options{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err == nil {
		e.Close()
		t.Fatal("expected the unavailable remote catalog to fail to mount")
	}
	if !strings.Contains(err.Error(), "curral_missing_test_catalog") ||
		!strings.Contains(logs.String(), "name=dynamic_view") {
		t.Fatalf("expected warning before remote mount failed, got error %v and log %q", err, logs.String())
	}
}
