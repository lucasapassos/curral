package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPartitionFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := openPartitionJobs(path)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Skipf("cannot create test symlink: %v", err)
	}
	if file, err := openPartitionJobs(path + ".link"); err == nil {
		file.Close()
		t.Fatal("partition job symlink accepted")
	}
}
