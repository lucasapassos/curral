package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lucasapassos/curral/internal/gateway"
	"github.com/lucasapassos/curral/internal/server"
)

func parseClusterPoolWorkers(entries []string) (map[string]gateway.Class, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	pools := make(map[string]gateway.Class, len(entries))
	classes := make(map[gateway.Class]bool, 2)
	for _, entry := range entries {
		name, id, ok := strings.Cut(entry, "=")
		class := gateway.Class(name)
		if !ok || !validWorkerID(id) || (class != gateway.Interactive && class != gateway.Batch) {
			return nil, errors.New("--pool-worker requires interactive=WORKER_ID or batch=WORKER_ID with a valid ID")
		}
		if _, exists := pools[id]; exists {
			return nil, fmt.Errorf("--pool-worker binds worker %q more than once", id)
		}
		pools[id] = class
		classes[class] = true
	}
	if len(classes) != 2 {
		return nil, errors.New("--pool-worker requires at least one binding for each of interactive and batch")
	}
	return pools, nil
}

func clusterFlagsSet(fs *flag.FlagSet, names ...string) bool {
	set := false
	fs.Visit(func(fl *flag.Flag) {
		set = set || slices.Contains(names, fl.Name)
	})
	for _, name := range names {
		env := "CURRAL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		if _, ok := os.LookupEnv(env); ok {
			return true
		}
	}
	return set
}

func validateClusterPools(fs *flag.FlagSet, f *clusterFlags) error {
	if len(f.admission.Pools) == 0 {
		if f.poolQuery != "" {
			return errors.New("--policy-pool-query requires --pool-worker")
		}
		if f.perUserConc != 0 || f.perActorConc != 0 || f.limitsQuery != "" {
			return errors.New("cluster does not support per-user or per-actor concurrency quotas or --policy-limits-query without --pool-worker")
		}
		return nil
	}
	if f.poolQuery == "" {
		return errors.New("--pool-worker requires --policy-pool-query")
	}
	if f.limitsQuery != "" && strings.TrimSpace(f.limitsQuery) == "" {
		return errors.New("--policy-limits-query must be a nonempty policy query when set")
	}
	if clusterFlagsSet(fs, "interactive-principal", "interactive-slots", "batch-slots") {
		return errors.New("--pool-worker cannot be combined with --interactive-principal, --interactive-slots or --batch-slots")
	}
	if len(f.workerResources) > 0 {
		if clusterFlagsSet(fs, "threads", "memory-limit", "max-temp-size") {
			return errors.New("--worker-resources cannot be combined with --threads, --memory-limit or --max-temp-size")
		}
		return nil
	}
	if f.threads <= 0 {
		return errors.New("--pool-worker requires positive --threads")
	}
	if !positiveClusterSize(f.memoryLimit) {
		return errors.New("--pool-worker requires a positive --memory-limit with an explicit DuckDB unit (e.g. 128MiB)")
	}
	if !positiveClusterSize(f.maxTempSize) {
		return errors.New("--pool-worker requires a positive --max-temp-size with an explicit DuckDB unit (e.g. 1GiB)")
	}
	return nil
}

var clusterSizePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?) *([a-zA-Z]+)$`)

func positiveClusterSize(size string) bool {
	parts := clusterSizePattern.FindStringSubmatch(size)
	if parts == nil {
		return false
	}
	var unit float64
	switch strings.ToLower(parts[2]) {
	case "b", "byte", "bytes":
		unit = 1
	case "kb":
		unit = 1e3
	case "mb":
		unit = 1e6
	case "gb":
		unit = 1e9
	case "tb":
		unit = 1e12
	case "kib":
		unit = 1 << 10
	case "mib":
		unit = 1 << 20
	case "gib":
		unit = 1 << 30
	case "tib":
		unit = 1 << 40
	default:
		return false
	}
	n, err := strconv.ParseFloat(parts[1], 64)
	bytes := n * unit
	return err == nil && bytes >= 1 && bytes < 1<<63
}

func (f *clusterFlags) validatePoolWorker(id string) error {
	if len(f.admission.Pools) > 0 && f.admission.Pools[id] == "" {
		return fmt.Errorf("worker %q requires a --pool-worker binding", id)
	}
	return nil
}

func (f *clusterFlags) validatePoolWorkers(workers map[string]string) error {
	for id := range workers {
		if err := f.validatePoolWorker(id); err != nil {
			return err
		}
	}
	return nil
}

func (f *clusterFlags) readWorkerInventory() (server.WorkerInventory, error) {
	inventory, err := readWorkerInventory(f.workerFile, f.auditLog)
	if err == nil {
		err = f.validatePoolWorkers(inventory.Workers)
	}
	if err != nil {
		return server.WorkerInventory{}, fmt.Errorf("--worker-file: %w", err)
	}
	return inventory, nil
}
