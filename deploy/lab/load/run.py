#!/usr/bin/env python3
"""Run mixed synthetic queries through a localhost TLS gateway forward."""

import workload


if __name__ == "__main__":
    args = workload.options(__doc__)
    raise SystemExit(workload.save(args, workload.remote(args)))
