package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// Successful locks belong to the process. Keep a raw descriptor (no Go
// finalizer) even after context cancellation, drain or handler collection.
func workerFence(path, worker, revision string) (string, string, error) {
	_, instance, previous, err := lockWorkerFence(path, worker, revision)
	if err != nil {
		return "", "", fmt.Errorf("worker fence %q: %w", path, err)
	}
	return instance, previous, nil
}

func fenceRecord(instance, nonce string) string {
	payload := "curral-v1 " + instance + " " + nonce
	digest := sha256.Sum256([]byte(payload))
	return payload + " " + hex.EncodeToString(digest[:]) + "\n"
}

func lockWorkerFence(path, worker, revision string) (int, string, string, error) {
	if !filepath.IsAbs(path) {
		return -1, "", "", errors.New("expected absolute worker fence path")
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return -1, "", "", err
	}
	keep := false
	defer func() {
		if !keep {
			syscall.Close(fd)
		}
	}()
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return -1, "", "", err
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return -1, "", "", err
	}
	// Kubernetes may grant the dedicated fsGroup read/write on remount.
	// Reject special bits, group execution and all access by others.
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Nlink != 1 || stat.Uid != uint32(os.Geteuid()) || stat.Mode&0o7017 != 0 ||
		(stat.Mode&0o060 != 0 && stat.Gid != uint32(os.Getegid())) {
		return -1, "", "", errors.New("expected private regular file with one link")
	}
	var secret [32]byte
	rand.Read(secret[:])
	nonce := hex.EncodeToString(secret[:])
	instance := fencedInstance(worker, revision, nonce)
	record := fenceRecord(instance, nonce)
	var previous string
	if stat.Size != 0 {
		b := make([]byte, len(record))
		if stat.Size != int64(len(b)) {
			return -1, "", "", errors.New("invalid fence size")
		}
		n, err := syscall.Pread(fd, b, 0)
		if err != nil {
			return -1, "", "", err
		}
		if n != len(b) {
			return -1, "", "", io.ErrUnexpectedEOF
		}
		var oldID, oldNonce string
		if _, err := fmt.Sscanf(string(b), "curral-v1 %s %s", &oldID, &oldNonce); err != nil || !quotaHex(oldID, 32) || !quotaHex(oldNonce, 64) || string(b) != fenceRecord(oldID, oldNonce) {
			return -1, "", "", errors.New("invalid fence record")
		}
		if fencedInstance(worker, revision, oldNonce) == oldID {
			previous = oldNonce
		}
	}
	// Never replace the locked inode. A torn write fails closed on restart.
	n, err := syscall.Pwrite(fd, []byte(record), 0)
	if err != nil {
		return -1, "", "", err
	}
	if n != len(record) {
		return -1, "", "", io.ErrShortWrite
	}
	if err := syscall.Fsync(fd); err != nil {
		return -1, "", "", err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return -1, "", "", err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return -1, "", "", err
	}
	keep = true
	return fd, instance, previous, nil
}
