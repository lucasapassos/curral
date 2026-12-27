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

func TestPersistentCoordinatorEpochPublication(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "epoch")
	epoch := strings.Repeat("a", 32)
	if err := publishCoordinatorEpoch(path, epoch, true); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishCoordinatorEpoch(path, epoch, true); err != nil {
		t.Fatal(err)
	}
	if publishCoordinatorEpoch(path, epoch, false) == nil || publishCoordinatorEpoch(path, strings.Repeat("b", 32), true) == nil {
		t.Fatal("reused an incompatible publication")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if publishCoordinatorEpoch(link, epoch, true) == nil || publishCoordinatorEpoch(dir, epoch, true) == nil {
		t.Fatal("accepted non-regular file")
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(info, after) {
		t.Fatal("publication replaced")
	}
	for _, data := range []string{"", epoch, epoch + "\n\n", epoch + "\nextra"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if publishCoordinatorEpoch(path, epoch, true) == nil {
			t.Fatal("accepted malformed publication")
		}
	}
}
