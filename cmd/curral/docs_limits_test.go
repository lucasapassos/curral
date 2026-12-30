package main

import (
	"strings"
	"testing"

	"github.com/lucasapassos/curral/internal/docs"
	"github.com/lucasapassos/curral/internal/rerank"
)

func TestDocumentLimitFlags(t *testing.T) {
	base := []string{"--catalog", "c.yaml", "--users", "u.yaml", "--policy", "p.rego"}
	f, err := parseFlags(base)
	if err != nil {
		t.Fatal(err)
	}
	if f.docsLimits != docs.DefaultLimits() || f.jevMaxDocBytes != rerank.DefaultMaxDocumentBytes {
		t.Fatalf("unexpected limit defaults: %+v, Jev %d", f.docsLimits, f.jevMaxDocBytes)
	}
	for _, tc := range []struct {
		flag  string
		value func(*serveFlags) int64
	}{
		{"docs-max-count", func(f *serveFlags) int64 { return int64(f.docsLimits.MaxCount) }},
		{"docs-max-bytes", func(f *serveFlags) int64 { return f.docsLimits.MaxBytes }},
		{"docs-max-sqls", func(f *serveFlags) int64 { return int64(f.docsLimits.MaxSQLs) }},
		{"docs-sql-validation-timeout", func(f *serveFlags) int64 { return int64(f.docsLimits.SQLValidationTimeout) }},
		{"docs-search-max-question-bytes", func(f *serveFlags) int64 { return int64(f.docsLimits.MaxQuestionBytes) }},
		{"jev-max-document-bytes", func(f *serveFlags) int64 { return int64(f.jevMaxDocBytes) }},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			env := "CURRAL_" + strings.ToUpper(strings.ReplaceAll(tc.flag, "-", "_"))
			value := "1"
			if tc.flag == "docs-sql-validation-timeout" {
				value = "1ns"
			}
			t.Setenv(env, value)
			f, err := parseFlags(base)
			if err != nil || tc.value(f) != 1 {
				t.Fatalf("could not set %s through its environment variable: %v", tc.flag, err)
			}
			f, err = parseFlags(append(base, "--"+tc.flag, "0"))
			if err != nil || tc.value(f) != 0 {
				t.Fatalf("could not disable %s through its flag: %v", tc.flag, err)
			}
			if _, err := parseFlags(append(base, "--"+tc.flag, "-"+value)); err == nil || !strings.Contains(err.Error(), "must be >= 0") {
				t.Fatalf("negative %s: %v", tc.flag, err)
			}
		})
	}
}
