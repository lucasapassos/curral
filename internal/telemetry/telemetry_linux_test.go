package telemetry

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestObserve(t *testing.T) {
	for _, group := range []string{"/", "/user.slice/user-1000.slice/libpod.scope"} {
		t.Run(group, func(t *testing.T) {
			proc, mount, spill := filepath.Join(t.TempDir(), "cgroup"), t.TempDir(), t.TempDir()
			write(t, proc, "1:name=systemd:/other\n0::"+group+"\n")
			dir := filepath.Join(mount, group)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				"cpu.max":        "200000 100000\n",
				"cpu.stat":       "user_usec 100\nusage_usec 500\nsystem_usec 400\n",
				"memory.current": "123\n",
				"memory.max":     "456\n",
			}
			for name, value := range files {
				write(t, filepath.Join(dir, name), value)
			}
			write(t, filepath.Join(spill, "temp"), "abc")
			r := observe(proc, mount, spill)
			if r.At.IsZero() || r.group != group || r.usage != 500 || r.quota != 200000 || r.period != 100000 || r.MemoryBytes != 123 || r.MemoryLimitBytes != 456 || r.SpillBytes != 3 {
				t.Fatalf("unexpected reading %+v", r)
			}
			for name, values := range map[string][]string{
				"cpu.max":        {"max 100000", "0 1", "1 0", "-1 100000", "1", "1 2 3"},
				"cpu.stat":       {"user_usec 3", "usage_usec -1", "usage_usec 4\nusage_usec 5"},
				"memory.current": {"", "-1"},
				"memory.max":     {"max", "0", "18446744073709551616"},
			} {
				path := filepath.Join(dir, name)
				for _, value := range values {
					write(t, path, value)
					if !observe(proc, mount, spill).At.IsZero() {
						t.Errorf("accepted %s = %q", name, value)
					}
				}
				write(t, path, files[name])
			}
			for _, invalid := range []string{"0::relative", "0::/../escape", "0::/a/../", "0::/\n0::/", "0::/missing", "1:cpu:/"} {
				write(t, proc, invalid)
				if !observe(proc, mount, spill).At.IsZero() {
					t.Errorf("accepted %q", invalid)
				}
			}
		})
	}
}

func TestSpillSize(t *testing.T) {
	dir := t.TempDir()
	if n, ok := spillSize(dir, 3); !ok || n != 0 {
		t.Fatalf("empty directory = %d, %v", n, ok)
	}
	write(t, filepath.Join(dir, "a"), "123")
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(nested, "b"), "4567")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := spillSize(link, 3); ok {
		t.Fatal("followed root symlink")
	}
	if err := os.Symlink(filepath.Join(nested, "b"), filepath.Join(dir, "other")); err != nil {
		t.Fatal(err)
	}
	if n, ok := spillSize(dir, 4); !ok || n != 3 {
		t.Fatalf("spill = %d, %v", n, ok)
	}
	if _, ok := spillSize(dir, 3); ok {
		t.Fatal("accepted partial scan")
	}
}

func TestFresh(t *testing.T) {
	now := time.Now()
	s := Sample{At: now, MemoryBytes: 42}
	got, ok := fresh(&s, now.Add(3*time.Second))
	if !ok || got != s {
		t.Fatal("expected fresh sample at boundary")
	}
	got.MemoryBytes = 0
	if s.MemoryBytes != 42 {
		t.Fatal("reader changed stored sample")
	}
	if _, ok := fresh(&s, now.Add(3*time.Second+time.Nanosecond)); ok {
		t.Fatal("accepted stale sample")
	}
	if _, ok := fresh(nil, now); ok {
		t.Fatal("accepted missing sample")
	}
}

func TestDelta(t *testing.T) {
	prev := reading{Sample: Sample{At: time.Now()}, quota: 50000, period: 100000, usage: 100}
	cur := prev
	cur.At = prev.At.Add(2 * time.Second)
	for usage, want := range map[uint64]int{100: 0, 250100: 250, 2000100: 1000} {
		cur.usage = usage
		if s := delta(prev, cur); s == nil || s.CPUPerMille != want {
			t.Errorf("usage %d got %+v, want %d", usage, s, want)
		}
	}
	stalled := cur
	stalled.At = prev.At.Add(MaxAge + time.Nanosecond)
	if delta(prev, stalled) != nil {
		t.Fatal("published an old average after a stalled observation")
	}
	cur.usage = 99
	if delta(prev, cur) != nil || delta(reading{}, cur) != nil || delta(prev, prev) != nil {
		t.Fatal("accepted invalid interval")
	}
	cur.usage = 100
	cur.quota++
	if delta(prev, cur) != nil {
		t.Fatal("accepted changed quota")
	}
}
