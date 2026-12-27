package server

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestWorkerFenceRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.fence")
	rev := strings.Repeat("a", 64)
	boot := func(worker, revision string) (int, string, string) {
		t.Helper()
		fd, id, previous, err := lockWorkerFence(path, worker, revision)
		if err != nil {
			t.Fatal(err)
		}
		return fd, id, previous
	}
	fd, id, previous := boot("one", rev)
	if previous != "" {
		t.Fatal("fresh file supplied proof")
	}
	runtime.GC()
	if _, _, _, err := lockWorkerFence(path, "one", rev); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("second owner", err)
	}
	// Only tests close the descriptor to simulate process termination.
	if err := syscall.Close(fd); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	fd, next, previous := boot("one", rev)
	if previous == "" || fencedInstance("one", rev, previous) != id || next == id {
		t.Fatal("missing predecessor proof")
	}
	syscall.Close(fd)
	fd, _, previous = boot("two", rev)
	if previous != "" {
		t.Fatal("wrong worker")
	}
	syscall.Close(fd)
	fd, _, previous = boot("two", strings.Repeat("b", 64))
	if previous != "" {
		t.Fatal("wrong revision")
	}
	syscall.Close(fd)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-2] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, proof, err := lockWorkerFence(path, "one", rev); err == nil || proof != "" {
		t.Fatal("corrupt record accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fd, _, previous = boot("one", rev)
	defer syscall.Close(fd)
	if previous != "" {
		t.Fatal("deleted record supplied proof")
	}
}

func TestWorkerFenceRejectsAlias(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workerFence(link, "one", "revision"); err == nil {
		t.Fatal("followed symlink")
	}
	if err := os.Link(file, link+"2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workerFence(file, "one", "revision"); err == nil {
		t.Fatal("overwrote shared inode")
	}
}
