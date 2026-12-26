package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrings(t *testing.T) {
	dir := t.TempDir()
	rule, data := filepath.Join(dir, "p.rego"), filepath.Join(dir, "d.json")
	for path, text := range map[string]string{
		rule: "package curral\n\nimport rego.v1\n\nallow if not \"db.main.Rule\" in input.tables\n",
		data: `{"masks": {"db.main.Key": {"c": "null"}}, "deny": ["db.main.Item"]}`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Strings([]string{rule, data})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got["db.main.Rule"], "p.rego:5") || got["db.main.Key"] != "data" || got["db.main.Item"] != "data" {
		t.Fatalf("got %v", got)
	}
}
