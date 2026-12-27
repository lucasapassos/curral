"""Sample a running local Podman container with private cgroup v2 and network namespaces.

The container needs a POSIX awk on PATH and a kernel that exposes memory.peak.
Each sample uses one exec. Reads are sequential and include the sampler's own
cgroup activity. Network totals cover all non-loopback interfaces in the
container's namespace. Sample the same running container across an interval.
"""

import subprocess


_CGROUP = "/sys/fs/cgroup/"
_NET_DEV = "/proc/net/dev"
_PATHS = (
    _CGROUP + "cpu.stat",
    _CGROUP + "cpu.max",
    _CGROUP + "memory.max",
    _CGROUP + "memory.swap.max",
    _CGROUP + "memory.peak",
    _CGROUP + "memory.events",
    _NET_DEV,
)
_CPU_KEYS = {
    "usage_usec": "cpu_usage_usec",
    "nr_periods": "cpu_nr_periods",
    "nr_throttled": "cpu_nr_throttled",
    "throttled_usec": "cpu_throttled_usec",
}
_OOM_KEYS = ("oom", "oom_kill")
_NETWORK_KEYS = ("rx_bytes", "tx_bytes")
_COUNTERS = (*_CPU_KEYS.values(), *_OOM_KEYS, *_NETWORK_KEYS)
_PEAK = "memory_peak_bytes"


def _uint(value: str, source: str) -> int:
    if not value.isascii() or not value.isdecimal():
        raise ValueError(f"{source} has an invalid unsigned integer: {value!r}")
    return int(value)


def _sections(output: str) -> dict[str, list[str]]:
    sections: dict[str, list[str]] = {}
    current = None
    for line in output.splitlines():
        if line in _PATHS:
            if line in sections:
                raise ValueError(f"duplicate sample section: {line}")
            current = sections[line] = []
        elif current is None:
            raise ValueError("missing sample section header")
        else:
            current.append(line)
    for path in _PATHS:
        if not sections.get(path):
            raise ValueError(f"missing or empty sample section: {path}")
    return sections


def _key_values(lines: list[str], source: str, required: tuple[str, ...]) -> dict[str, int]:
    values = {}
    for line in lines:
        fields = line.split()
        if len(fields) != 2 or fields[0] in values:
            raise ValueError(f"{source} has a malformed or duplicate counter: {line!r}")
        name, value = fields
        values[name] = _uint(value, f"{source} {name}")
    for name in required:
        if name not in values:
            raise ValueError(f"{source} is missing {name}")
    return values


def _network(lines: list[str]) -> dict[str, int]:
    headers = [line.partition("|")[0].strip() for line in lines[:2]]
    if headers != ["Inter-", "face"]:
        raise ValueError(f"{_NET_DEV} has invalid headers")
    values = dict.fromkeys(_NETWORK_KEYS, 0)
    interfaces = set()
    for line in lines[2:]:
        name, colon, fields = line.rpartition(":")
        name = name.strip()
        counters = fields.split()
        if not colon or not name or name in interfaces or len(counters) != 16:
            raise ValueError(f"{_NET_DEV} has a malformed or duplicate interface: {line!r}")
        interfaces.add(name)
        counters = [_uint(value, f"{_NET_DEV} {name}") for value in counters]
        if name != "lo":
            for key, count in zip(_NETWORK_KEYS, (counters[0], counters[8])):
                values[key] += count
                values[f"{key}:{name}"] = count
    return values


def _parse_sample(output: str, cpus: int, memory_mib: int) -> dict[str, int]:
    files = _sections(output)
    cpu_max_lines = files[_CGROUP + "cpu.max"]
    cpu_max = cpu_max_lines[0].split()
    if len(cpu_max_lines) != 1 or len(cpu_max) != 2:
        raise ValueError("cpu.max must contain a quota and period")
    quota, period = (_uint(value, "cpu.max") for value in cpu_max)
    if period == 0 or quota != cpus * period:
        raise ValueError(f"cpu.max does not match {cpus} CPUs: {' '.join(cpu_max)}")

    for filename, expected in (("memory.max", memory_mib * 1024**2), ("memory.swap.max", 0)):
        actual = _uint("\n".join(files[_CGROUP + filename]).strip(), filename)
        if actual != expected:
            raise ValueError(f"{filename} is {actual}, expected {expected} bytes")

    cpu = _key_values(files[_CGROUP + "cpu.stat"], "cpu.stat", tuple(_CPU_KEYS))
    memory = _key_values(files[_CGROUP + "memory.events"], "memory.events", _OOM_KEYS)
    peak = _uint("\n".join(files[_CGROUP + "memory.peak"]).strip(), "memory.peak")
    return {
        **{key: cpu[name] for name, key in _CPU_KEYS.items()},
        **{key: memory[key] for key in _OOM_KEYS},
        **_network(files[_NET_DEV]),
        _PEAK: peak,
    }


def sample(container: str, cpus: int, memory_mib: int) -> dict[str, int]:
    """Read cumulative counters, including per-interface bytes, and validate limits."""
    if not isinstance(container, str) or not container:
        raise ValueError("expected a container name or ID")
    if type(cpus) is not int or cpus <= 0 or type(memory_mib) is not int or memory_mib <= 0:
        raise ValueError("expected positive integer CPU and memory limits")
    command = [
        "podman", "--remote=false", "exec", "--", container, "awk",
        "FNR == 1 { print FILENAME } { print }", *_PATHS,
    ]
    try:
        result = subprocess.run(command, check=True, capture_output=True, text=True, timeout=10)
    except subprocess.CalledProcessError as exc:
        detail = (exc.stderr or "").strip()
        raise RuntimeError(f"podman exec failed for {container!r} (exit {exc.returncode}): {detail}") from exc
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise RuntimeError(f"could not sample {container!r} through podman exec: {exc}") from exc
    return _parse_sample(result.stdout, cpus, memory_mib)


def delta(before: dict[str, int], after: dict[str, int]) -> dict[str, int]:
    """Return interval counters and the final lifetime memory peak in bytes.

    Reject counter decreases and changes to the non-loopback interface set.
    A restart that restores all counters before the next sample is undetectable.
    """
    if before.keys() != after.keys():
        raise ValueError("sample counters or non-loopback interfaces changed")
    for key in (*_COUNTERS, _PEAK):
        if key not in before:
            raise ValueError(f"sample is missing {key}")
    for key, start in before.items():
        end = after[key]
        if type(start) is not int or type(end) is not int or start < 0 or end < 0:
            raise ValueError(f"invalid sample counter: {key}")
        if end < start:
            raise ValueError(f"sample counter decreased: {key}")
    for key in _NETWORK_KEYS:
        interface_keys = [name for name in before if name.startswith(f"{key}:")]
        if any(reading[key] != sum(reading[name] for name in interface_keys) for reading in (before, after)):
            raise ValueError(f"sample network total disagrees with interface counters: {key}")
    return {**{key: after[key] - before[key] for key in _COUNTERS}, _PEAK: after[_PEAK]}
