package gateway

import "errors"

// WorkerResources is the per-process DuckDB budget, shared by all its slots.
// The operator pins the entire ID-to-budget map to the cluster revision.
type WorkerResources struct {
	Threads   int `json:"threads"`
	MemoryMiB int `json:"memory_mib"`
	TempMiB   int `json:"temp_mib"`
}

// ValidateResources requires an exact match, including reserved inventory IDs.
// An empty resource map preserves the original homogeneous cluster contract.
func ValidateResources(pools map[string]Class, resources map[string]WorkerResources) error {
	if len(resources) == 0 {
		return nil
	}
	if len(resources) != len(pools) {
		return errors.New("--worker-resources requires one profile per --pool-worker")
	}
	for id, r := range resources {
		if id == "" || (pools[id] != Interactive && pools[id] != Batch) {
			return errors.New("--worker-resources requires a matching dedicated pool binding")
		}
		if r.Threads < 1 || r.Threads > 65535 || r.MemoryMiB < 1 || r.MemoryMiB > 2147483647 ||
			r.TempMiB < 1 || r.TempMiB > 2147483647 {
			return errors.New("invalid --worker-resources budget")
		}
	}
	return nil
}
