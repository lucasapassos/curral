package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func journalTestTicket() clusterTicket {
	return clusterTicket{Version: clusterVersion, Revision: quotaDigest("revision"), WorkerID: "worker-1", InstanceID: quotaID(), RequestID: "req_1", DeadlineMS: 1}
}

func openTestJournal(t *testing.T, path, epoch, revision string) *gatewayJournal {
	t.Helper()
	j, err := openGatewayJournal(path, epoch, revision)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := j.close(); err != nil {
			t.Error(err)
		}
	})
	return j
}

func rejectTestJournal(t *testing.T, path, epoch, revision string) {
	t.Helper()
	if j, err := openGatewayJournal(path, epoch, revision); err == nil {
		j.close()
		t.Fatal("unsafe journal accepted")
	}
}

func TestGatewayJournalRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	epoch, id, ticket := quotaID(), quotaID(), journalTestTicket()
	j := openTestJournal(t, path, epoch, ticket.Revision)
	if other, err := openGatewayJournal(path, epoch, ticket.Revision); !errors.Is(err, syscall.EWOULDBLOCK) {
		if other != nil {
			other.close()
		}
		t.Fatal("missing exclusive lock", err)
	}
	if err := j.save(id, ticket); err != nil {
		t.Fatal(err)
	}
	other := ticket
	other.RequestID = "other"
	if j.save(id, other) == nil || j.save(quotaID(), ticket) == nil {
		t.Fatal("accepted collision")
	}
	delete(j.pending(), id)
	if j.pending()[id] != ticket {
		t.Fatal("snapshot mutated journal")
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	if j.save(quotaID(), other) == nil || j.remove(id) == nil {
		t.Fatal("closed journal allowed mutations")
	}
	nextEpoch, nextRevision := quotaID(), quotaDigest("new")
	rejectTestJournal(t, path, nextEpoch, ticket.Revision)
	rejectTestJournal(t, path, epoch, nextRevision)
	j = openTestJournal(t, path, epoch, ticket.Revision)
	if got := j.pending(); len(got) != 1 || got[id] != ticket {
		t.Fatal("lost orphan")
	}
	if err := j.remove(id); err != nil {
		t.Fatal(err)
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	if len(openTestJournal(t, path, nextEpoch, nextRevision).pending()) != 0 {
		t.Fatal("removed lease returned")
	}
}

func TestGatewayJournalInvalidInputs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	epoch, ticket := quotaID(), journalTestTicket()
	rejectTestJournal(t, "relative", epoch, ticket.Revision)
	rejectTestJournal(t, path, "", ticket.Revision)
	rejectTestJournal(t, path, epoch, strings.Repeat("A", 64))
	j := openTestJournal(t, path, epoch, ticket.Revision)
	for _, change := range []func(*clusterTicket){
		func(c *clusterTicket) { c.Version++ },
		func(c *clusterTicket) { c.Revision = quotaDigest("other") },
		func(c *clusterTicket) { c.WorkerID = "bad id" },
		func(c *clusterTicket) { c.InstanceID = "wrong" },
		func(c *clusterTicket) { c.RequestID = "../" },
		func(c *clusterTicket) { c.DeadlineMS = 0 },
	} {
		bad := ticket
		change(&bad)
		if j.save(quotaID(), bad) == nil {
			t.Fatal("invalid ticket accepted")
		}
	}
	if j.save("../escape", ticket) == nil || j.remove("../escape") == nil {
		t.Fatal("invalid lease accepted")
	}
	if names, err := os.ReadDir(path); err != nil || len(names) != 0 {
		t.Fatal("invalid entry persisted", err)
	}
}

func TestGatewayJournalDamagedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	epoch, id, ticket := quotaID(), quotaID(), journalTestTicket()
	j := openTestJournal(t, path, epoch, ticket.Revision)
	if err := j.save(id, ticket); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, id)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("req_1"), []byte("req_2"), 1)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	if j.remove(id) == nil || j.pending()[id] != ticket {
		t.Fatal("discarded damaged entry")
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{data, data[:12], bytes.Repeat([]byte("x"), 4097)} {
		if err := os.WriteFile(file, bad, 0600); err != nil {
			t.Fatal(err)
		}
		rejectTestJournal(t, path, epoch, ticket.Revision)
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, bad) {
			t.Fatal("changed damaged entry", err)
		}
	}
}

func TestGatewayJournalUnsafePaths(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "journal")
	epoch, id, ticket := quotaID(), quotaID(), journalTestTicket()
	j := openTestJournal(t, path, epoch, ticket.Revision)
	file := filepath.Join(path, id)
	target := filepath.Join(parent, "target")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, file); err != nil {
		t.Fatal(err)
	}
	if j.save(id, ticket) == nil {
		t.Fatal("overwrote symlink")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "keep" {
		t.Fatal("changed target", err)
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	rejectTestJournal(t, path, epoch, ticket.Revision)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	rejectTestJournal(t, alias, epoch, ticket.Revision)
	rejectTestJournal(t, filepath.Join(alias, "child"), epoch, ticket.Revision)
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	rejectTestJournal(t, path, epoch, ticket.Revision)
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	j = openTestJournal(t, path, epoch, ticket.Revision)
	if err := j.save(id, ticket); err != nil {
		t.Fatal(err)
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(parent, "link")); err != nil {
		t.Fatal(err)
	}
	rejectTestJournal(t, path, epoch, ticket.Revision)
}

func TestGatewayJournalConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	epoch, ticket := quotaID(), journalTestTicket()
	j := openTestJournal(t, path, epoch, ticket.Revision)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			id, c := quotaID(), ticket
			c.RequestID = id
			if err := j.save(id, c); err != nil {
				t.Error(err)
				return
			}
			if j.pending()[id] != c {
				t.Error("lost ticket")
			}
			if i%2 == 0 {
				if err := j.remove(id); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	if len(openTestJournal(t, path, epoch, ticket.Revision).pending()) != 8 {
		t.Fatal("wrong number of recovered entries")
	}
}
