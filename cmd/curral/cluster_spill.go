package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const (
	spillHTTPFSFilename = "httpfs.duckdb_extension"
	maxSpillHTTPFSBytes = 128 << 20
)

// stageClusterSpillHTTPFS copies into the process-private cluster work directory.
// Hash the bytes while copying so DuckDB opens the verified copy.
func stageClusterSpillHTTPFS(ctx context.Context, f *clusterFlags, workDir string) (staged string, err error) {
	path, err := filepath.EvalSymlinks(f.spillHTTPFS)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) || !clusterLocalPath(path) {
		return "", errors.New("spill extension must resolve to an absolute local file")
	}
	before, err := clusterRegularFile(path)
	if err != nil {
		return "", err
	}
	if before.Size() == 0 || before.Size() > maxSpillHTTPFSBytes {
		return "", errors.New("spill extension must be nonempty and no larger than 128 MiB")
	}
	// A FIFO substituted after the preflight stat must not block startup.
	source, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer source.Close()
	stop := context.AfterFunc(ctx, func() { _ = source.Close() })
	defer stop()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() != before.Size() {
		return "", errors.New("spill extension changed while opening it")
	}
	if err := verifyClusterAuditInput(f.auditLog, info, "spill extension"); err != nil {
		return "", err
	}

	dest, err := filepath.Abs(filepath.Join(workDir, spillHTTPFSFilename))
	if err != nil {
		return "", err
	}
	copyFile, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, copyFile.Close())
		if err != nil {
			staged = ""
			err = errors.Join(err, os.Remove(dest))
		}
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(copyFile, hash), io.LimitReader(source, maxSpillHTTPFSBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxSpillHTTPFSBytes || n != info.Size() {
		return "", errors.New("spill extension changed size while copying it")
	}
	if hex.EncodeToString(hash.Sum(nil)) != f.spillHTTPFSSHA256 {
		return "", errors.New("spill extension digest does not match --spill-httpfs-sha256")
	}
	return dest, ctx.Err()
}
