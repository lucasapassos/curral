package engine

import "testing"

func TestWorkerResourceSettings(t *testing.T) {
	e := newEngine(t, Options{Threads: 2, MemoryLimit: "128MiB", TempDir: t.TempDir(), MaxTempSize: "256MiB"})
	// Check DuckDB itself through a trusted test connection. The public SQL
	// surface must continue to reject settings inspection.
	var threads int
	var memory, temp string
	err := e.db.QueryRowContext(t.Context(), "SELECT current_setting('threads'), "+
		"current_setting('memory_limit'), current_setting('max_temp_directory_size')").Scan(&threads, &memory, &temp)
	if err != nil || threads != 2 || memory != "128.0 MiB" || temp != "256.0 MiB" {
		t.Fatalf("DuckDB resources %d, %q, %q, error %v", threads, memory, temp, err)
	}
}
