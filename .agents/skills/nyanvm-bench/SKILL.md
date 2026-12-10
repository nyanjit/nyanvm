---
name: nyanvm-bench
description: "Measure NyanVM's performance on the shared, heterogeneous host: steady-state and single-run compute (/bench), busybox script startup, and system-call costs (sysbench), comparing two NyanVM binaries pinned to idle Cortex-X925 cores and interleaved. Use before reporting any before/after number."
user-invocable: true
allowed-tools: Bash, Read, Write, Edit, Grep, Glob
---

# NyanVM benchmarks

The host is busy and heterogeneous (Cortex-X925 big cores 5-9 and 15-19, slower cores elsewhere), and other projects run on it. An unpinned run can land on a slow or loaded core and differ by tens of percent. Every comparison here is between two binaries, pinned to the two currently idlest X925 cores, run alternately.

## Binaries

Build both sides from the tree, never with `git stash` (other agents and the user edit the main tree):

```sh
W=.agents-workspace/tmp
go build -o $W/nyanvm-b ./cmd/nyanvm                     # the change
git worktree add $W/base HEAD && go build -C $W/base -o ../nyanvm-a ./cmd/nyanvm   # the base
```

Remove the worktree afterwards (`git worktree remove $W/base`).

## Comparing

`ab.sh` (next to this file) picks the two idlest X925 cores from `/proc/stat`, then runs A and B alternately ROUNDS times and prints per-benchmark medians and ranges:

```sh
.agents/skills/nyanvm-bench/ab.sh 5 $W/nyanvm-a $W/nyanvm-b -- -root $W/broot -e REPEAT=5 /bench
```

- **Steady state**: `-e REPEAT=5 /bench` reports the best of the repeats per benchmark (fib, fnv, memcpy, strlen, sieve, qsort): translation is warm, regions are promoted.
- **Single run**: `/bench` without REPEAT includes translation, interpretation and promotion.
- **Startup**: time a busybox shell script end to end (`-root` with a static busybox, `/bin/sh -c "$SCRIPT"`), 11-15 interleaved runs per side, medians.
- **System calls**: `testdata/bench/sysbench.c` (getppid, read64, pipe, fork), the paths unkernel publishes numbers for.

To pass environment knobs (`NYANVM_INTERP`, `NYANVM_HOT`, ...) to one side, wrap it in a two-line script that exports them and execs the binary.

## Reporting

- State the method: cores, rounds, interleaving, steady state or single run.
- Report medians with ranges; call a difference real only when the ranges do not overlap or it repeats across reruns.
- Record before/after numbers in `.agents/docs/JOURNAL.md`.
- A change that should not affect code generation is checked with `go test -run TestCodeQuality -v ./bt` (host instructions per guest instruction) as well.
