package server

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// The directory itself is the lock inode. Each immutable file is named
// by its lease ID. Only outstanding records bind the volume to an epoch.
type gatewayJournal struct {
	mu              sync.Mutex
	dir             *os.File
	epoch, revision string
	entries         map[string]clusterTicket
	requests        map[journalRequest]bool
	writeErr        error
}

type journalRequest struct{ worker, instance, request string }

func journalKey(t clusterTicket) journalRequest {
	return journalRequest{t.WorkerID, t.InstanceID, t.RequestID}
}

type journalRecord struct {
	Epoch  string        `json:"epoch"`
	Lease  string        `json:"lease"`
	Ticket clusterTicket `json:"ticket"`
}

// Match the CLI worker ID grammar. A past deadline is still recoverable.
func (j *gatewayJournal) valid(id string, t clusterTicket) bool {
	return quotaHex(id, 32) && t.Version == clusterVersion && t.Revision == j.revision &&
		quotaHex(t.InstanceID, 32) && validWorkerRequestID(t.RequestID) && t.DeadlineMS > 0 &&
		t.WorkerID != "" && len(t.WorkerID) <= 253 &&
		strings.IndexFunc(t.WorkerID, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '=' }) < 0
}

func journalDir(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errors.New("expected clean absolute gateway journal path")
	}
	const flags = syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_RDONLY
	fd, err := syscall.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	// Pin every component, including the trusted PVC parent. Only the
	// journal directory itself may be missing.
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Dir(path), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := syscall.Openat(fd, part, flags, 0)
		syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	defer syscall.Close(fd)
	name := filepath.Base(path)
	if err := syscall.Mkdirat(fd, name, 0700); err != nil && err != syscall.EEXIST {
		return nil, err
	}
	child, err := syscall.Openat(fd, name, flags, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(child), path)
	if err = syscall.Flock(child, syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		err = journalPrivate(child, true)
	}
	if err == nil {
		err = syscall.Fsync(fd)
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// As with the worker fence, allow a dedicated Kubernetes fsGroup on
// remount. Directories can also inherit setgid from the PVC.
func journalPrivate(fd int, dir bool) error {
	var s syscall.Stat_t
	if err := syscall.Fstat(fd, &s); err != nil {
		return err
	}
	ok := s.Uid == uint32(os.Geteuid()) && (s.Mode&0070 == 0 || s.Gid == uint32(os.Getegid()))
	if dir {
		ok = ok && s.Mode&syscall.S_IFMT == syscall.S_IFDIR && s.Mode&05007 == 0
	} else {
		ok = ok && s.Mode&syscall.S_IFMT == syscall.S_IFREG && s.Mode&07017 == 0 && s.Nlink == 1
	}
	if !ok {
		return errors.New("expected private gateway journal directory and single-link regular files")
	}
	return nil
}

func openGatewayJournal(path, epoch, revision string) (*gatewayJournal, error) {
	if !quotaHex(epoch, 32) || !quotaHex(revision, 64) {
		return nil, errors.New("invalid gateway journal epoch or revision")
	}
	dir, err := journalDir(path)
	if err != nil {
		return nil, err
	}
	j := &gatewayJournal{dir: dir, epoch: epoch, revision: revision, entries: make(map[string]clusterTicket), requests: make(map[journalRequest]bool)}
	if err := j.load(); err != nil {
		dir.Close()
		return nil, err
	}
	return j, nil
}

func (j *gatewayJournal) load() error {
	for {
		names, err := j.dir.Readdirnames(128)
		if err == io.EOF {
			return j.dir.Sync()
		}
		if err != nil {
			return err
		}
		for _, id := range names {
			if len(j.entries) >= maxQuotaLeases || !quotaHex(id, 32) {
				return errors.New("invalid or oversized gateway journal")
			}
			t, err := j.read(id)
			if err != nil {
				return err
			}
			if _, exists := j.entries[id]; exists || j.requests[journalKey(t)] {
				return errors.New("duplicate gateway journal entry")
			}
			j.entries[id], j.requests[journalKey(t)] = t, true
		}
	}
}

func (j *gatewayJournal) read(id string) (clusterTicket, error) {
	fd, err := syscall.Openat(int(j.dir.Fd()), id, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return clusterTicket{}, err
	}
	f := os.NewFile(uintptr(fd), id)
	defer f.Close()
	if err := journalPrivate(fd, false); err != nil {
		return clusterTicket{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return clusterTicket{}, err
	}
	var r journalRecord
	if len(data) > 4096 || len(data) < 64 || quotaDigest(string(data[64:])) != string(data[:64]) ||
		!quotaDecode(data[64:], &r) || r.Lease != id || r.Epoch != j.epoch || !j.valid(id, r.Ticket) {
		return clusterTicket{}, errors.New("invalid gateway journal record or mismatched epoch or revision")
	}
	return r.Ticket, nil
}

func (j *gatewayJournal) save(id string, t clusterTicket) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dir == nil {
		return os.ErrClosed
	}
	if j.writeErr != nil {
		return j.writeErr
	}
	if !j.valid(id, t) || len(j.entries) >= maxQuotaLeases {
		return errors.New("invalid entry or full gateway journal")
	}
	if _, exists := j.entries[id]; exists || j.requests[journalKey(t)] {
		return os.ErrExist
	}
	data, err := json.Marshal(journalRecord{j.epoch, id, t})
	if err != nil {
		return err
	}
	fd, err := syscall.Openat(int(j.dir.Fd()), id, syscall.O_CREAT|syscall.O_EXCL|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	// Never truncate or clean up an uncertain write. A torn record blocks
	// restart, and further admissions stop until the journal is reopened.
	f := os.NewFile(uintptr(fd), id)
	if _, err = f.WriteString(quotaDigest(string(data)) + string(data)); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close(), j.dir.Sync())
	if err != nil {
		j.writeErr = err
		return err
	}
	j.entries[id], j.requests[journalKey(t)] = t, true
	return nil
}

func (j *gatewayJournal) remove(id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dir == nil {
		return os.ErrClosed
	}
	t, ok := j.entries[id]
	if !ok {
		return os.ErrNotExist
	}
	// Recheck the binding before deleting the only recovery copy.
	got, err := j.read(id)
	if err != nil {
		return err
	}
	if got != t {
		return errors.New("gateway journal entry changed")
	}
	if err := syscall.Unlinkat(int(j.dir.Fd()), id); err != nil {
		return err
	}
	if err := j.dir.Sync(); err != nil {
		return err
	}
	delete(j.entries, id)
	delete(j.requests, journalKey(t))
	return nil
}

func (j *gatewayJournal) pending() map[string]clusterTicket {
	j.mu.Lock()
	defer j.mu.Unlock()
	return maps.Clone(j.entries)
}

func (j *gatewayJournal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dir == nil {
		return nil
	}
	err := j.dir.Close()
	j.dir = nil
	return err
}
