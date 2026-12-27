package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaEpochExclusivePublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epoch")
	epoch := strings.Repeat("a", 32)
	if err := publishQuotaEpoch(path, epoch); err != nil {
		t.Fatal(err)
	}
	if err := publishQuotaEpoch(path, strings.Repeat("b", 32)); !errors.Is(err, os.ErrExist) {
		t.Fatalf("replacement: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != epoch+"\n" {
		t.Fatal("epoch changed or incomplete", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("epoch file is not private", err)
	}
}
