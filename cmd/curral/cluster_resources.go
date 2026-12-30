package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lucasapassos/curral/internal/gateway"
)

func parseWorkerResources(entries []string, pools map[string]gateway.Class) (map[string]gateway.WorkerResources, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	resources := make(map[string]gateway.WorkerResources, len(entries))
	for _, entry := range entries {
		id, raw, ok := strings.Cut(entry, "=")
		fields := strings.SplitN(raw, ":", 4)
		if !ok || !validWorkerID(id) || len(fields) != 3 {
			return nil, errors.New("--worker-resources requires ID=THREADS:MEMORY_MIB:TEMP_MIB")
		}
		if _, ok := resources[id]; ok {
			return nil, fmt.Errorf("--worker-resources defines worker %q more than once", id)
		}
		threads, threadErr := strconv.ParseUint(fields[0], 10, 16)
		memory, memoryErr := strconv.ParseUint(fields[1], 10, 31)
		temp, tempErr := strconv.ParseUint(fields[2], 10, 31)
		if threadErr != nil || memoryErr != nil || tempErr != nil || threads == 0 || memory == 0 || temp == 0 {
			return nil, fmt.Errorf("--worker-resources for %q requires positive decimal integers up to 65535 threads and 2147483647 MiB each for memory and temp", id)
		}
		resources[id] = gateway.WorkerResources{Threads: int(threads), MemoryMiB: int(memory), TempMiB: int(temp)}
	}
	if err := gateway.ValidateResources(pools, resources); err != nil {
		return nil, err
	}
	return resources, nil
}
