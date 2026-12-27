package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/lucasapassos/curral/internal/auth"
	"github.com/lucasapassos/curral/internal/config"
	"github.com/lucasapassos/curral/internal/partition"
	"github.com/lucasapassos/curral/internal/server"
)

const (
	maxWorkerInventoryBytes = 1 << 20
	maxWorkerInventoryCount = 1024
)

func validateGatewayFlags(f *clusterFlags) error {
	a := f.admission
	if a.InteractiveSlots < 0 || a.BatchSlots < 0 || a.QueuePerClass < 0 || a.QueuePerIdentity < 0 ||
		a.MaxPerIdentity < 0 || a.QueueTimeout < 0 {
		return errors.New("gateway admission limits must be nonnegative")
	}
	if a.InteractiveSlots > math.MaxInt-a.BatchSlots {
		return errors.New("combined gateway slot reservations are too large")
	}
	if (a.QueuePerClass > 0) != (a.QueuePerIdentity > 0) || (a.QueuePerClass > 0) != (a.QueueTimeout > 0) {
		return errors.New("--queue-per-class, --queue-per-identity and --queue-timeout must all be positive to enable queueing")
	}
	if a.QueuePerIdentity > a.QueuePerClass {
		return errors.New("--queue-per-identity cannot exceed --queue-per-class")
	}
	seen := make(map[string]bool, len(f.interactivePrincipals))
	for _, key := range f.interactivePrincipals {
		method, name, _ := strings.Cut(key, ":")
		if (method != auth.MethodBasic && method != auth.MethodAPIKey) || name == "" || name != strings.TrimSpace(name) ||
			!utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) ||
			(method == auth.MethodBasic && strings.Contains(name, ":")) || seen[key] {
			return errors.New("--interactive-principal requires unique basic:NAME or api_key:NAME entries")
		}
		seen[key] = true
	}
	if a.InteractiveSlots > 0 && len(seen) == 0 {
		return errors.New("--interactive-slots requires at least one --interactive-principal")
	}
	if f.gatewayMetricsListen != "" {
		addr, err := netip.ParseAddrPort(f.gatewayMetricsListen)
		if err != nil || addr.Addr().Zone() != "" || !addr.Addr().Unmap().IsLoopback() {
			return errors.New("--metrics-listen requires a literal loopback IP and numeric TCP port")
		}
	}
	return nil
}

func readPartitionJobs(path, auditPath string, cat *config.Catalog) (map[string]partition.Job, error) {
	const limit = partition.MaxConfigBytes
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("expected a regular jobs file up to 64 KiB")
	}
	if err := verifyClusterAuditInput(auditPath, info, "partition jobs"); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("could not read bounded jobs file")
	}
	jobs, err := partition.Parse(data)
	if err != nil {
		return nil, err
	}
	attached := make(map[string]bool)
	for _, db := range cat.Databases {
		attached[db.Name] = true
	}
	for _, job := range jobs {
		if !attached[job.Database] {
			return nil, errors.New("job database must match a catalog snapshot")
		}
	}
	return jobs, nil
}

func readWorkerInventory(path, auditPath string) (server.WorkerInventory, error) {
	// Reject special files before opening and verify the opened descriptor after
	// following any symlinks or observing an atomic replacement.
	if _, err := clusterRegularFile(path); err != nil {
		return server.WorkerInventory{}, err
	}
	// A FIFO substituted after the preflight stat must not block the reload.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return server.WorkerInventory{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return server.WorkerInventory{}, err
	}
	if !info.Mode().IsRegular() {
		return server.WorkerInventory{}, errors.New("expected a regular worker inventory file")
	}
	if err := verifyClusterAuditInput(auditPath, info, "worker inventory"); err != nil {
		return server.WorkerInventory{}, err
	}
	if info.Size() > maxWorkerInventoryBytes {
		return server.WorkerInventory{}, errors.New("worker inventory exceeds 1 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxWorkerInventoryBytes+1))
	if err != nil {
		return server.WorkerInventory{}, err
	}
	if len(data) > maxWorkerInventoryBytes {
		return server.WorkerInventory{}, errors.New("worker inventory exceeds 1 MiB")
	}
	return decodeWorkerInventory(data)
}

func verifyClusterAuditInput(auditPath string, input os.FileInfo, inputName string) error {
	var auditInfo os.FileInfo
	var err error
	if auditPath == "-" {
		auditInfo, err = os.Stdout.Stat()
	} else {
		auditInfo, err = os.Stat(auditPath)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect audit output: %w", err)
	}
	if auditInfo != nil && os.SameFile(input, auditInfo) {
		return fmt.Errorf("cluster audit output overlaps the %s", inputName)
	}
	return nil
}

func decodeWorkerInventory(data []byte) (server.WorkerInventory, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	var generation uint64
	var entries []string
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return server.WorkerInventory{}, errors.New("worker inventory must be a JSON object")
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return server.WorkerInventory{}, errors.New("invalid worker inventory field")
		}
		switch key {
		case "generation":
			if generation != 0 || d.Decode(&generation) != nil || generation == 0 {
				return server.WorkerInventory{}, errors.New("worker inventory requires one positive integer generation")
			}
		case "workers":
			if entries != nil {
				return server.WorkerInventory{}, errors.New("duplicate workers field in worker inventory")
			}
			entries, err = decodeInventoryWorkers(d)
			if err != nil {
				return server.WorkerInventory{}, err
			}
		default:
			return server.WorkerInventory{}, errors.New("unknown field in worker inventory")
		}
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') || generation == 0 || entries == nil {
		return server.WorkerInventory{}, errors.New("worker inventory requires generation and workers fields")
	}
	if _, err := d.Token(); err != io.EOF {
		return server.WorkerInventory{}, errors.New("unexpected data after worker inventory")
	}
	if len(entries) == 0 {
		return server.WorkerInventory{Generation: generation, Workers: map[string]string{}}, nil
	}
	workers, err := parseWorkerOrigins(entries)
	if err != nil {
		return server.WorkerInventory{}, err
	}
	return server.WorkerInventory{Generation: generation, Workers: workers}, nil
}

func decodeInventoryWorkers(d *json.Decoder) ([]string, error) {
	if token, err := d.Token(); err != nil || token != json.Delim('[') {
		return nil, errors.New("worker inventory workers must be an array of strings")
	}
	entries := []string{}
	for d.More() {
		if len(entries) == maxWorkerInventoryCount {
			return nil, fmt.Errorf("worker inventory exceeds %d workers", maxWorkerInventoryCount)
		}
		token, err := d.Token()
		entry, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("worker inventory workers must be an array of strings")
		}
		entries = append(entries, entry)
	}
	if token, err := d.Token(); err != nil || token != json.Delim(']') {
		return nil, errors.New("invalid workers array in worker inventory")
	}
	return entries, nil
}
