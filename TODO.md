# TODO

Open follow-ups, in dated sections. Check items off when done; do not rewrite checked items.

## Host portability (2026-12-11)

- [ ] **Verify native execution on Apple Silicon macOS.** The Darwin Sentry patch and NyanVM host adapters cross-build. Run the mapping and fault tests, guest fork and exit, piped stdio, a terminal session, and both execution modes with a linux/arm64 image on macOS.

- [ ] **Enable script-free Go module consumption on Darwin.** Use upstream Darwin support or a Darwin-capable Sentry module maintained outside the NyanVM repository. Keep the NyanVM integration in this repository. Resolve the published nyanjit dependency on the missing `backend/v0.0.0` tag, then verify versioned `go install` from an empty directory.

## Real-world images (2026-12-11)

- [ ] **Serve image layers lazily instead of copying the whole image into memory.** `python:3.14-trixie` takes about 2.4 s and 1.3 GB RSS to start, nearly all of it `vm/tar.go` writing 1.2 GB into tmpfs. Options: an overlay with a read-only lower layer served from the cached layer blobs, or gVisor's file server in-process (`runsc/fsgofer`, which stretches the "no runsc" rule: the user's call).
- [ ] **`-root` loses ownership and hard links.** `populate` in `vm/vm.go` copies host files as root-owned and duplicates hard links; images go through `vm/tar.go`, which keeps both.
- [ ] **Volumes, bind mounts and port publishing** for `-image`, and OCI runtime bundles (`config.json`).
- [ ] **NEON crypto and table lookups run through `Emulate`**, one exit to Go per instruction: TBL/TBX, SLI/SRI and the long multiplies are interpreter-only. TBL needs a dynamic byte shuffle in nyanjit's IR (asked).
- [ ] **End-to-end tests for networking and the console**: loopback TCP/UDP, getaddrinfo with the default `/etc/hosts`, and a REPL under a pseudo-terminal were checked by hand only.

## nyanjit follow-ups (2026-12-11)

- [x] **64-bit compare against 1<<63 fails to encode** (nyanjit fix round in progress). When it lands: check that `TestDiffCompareConstant` translates its sequences as one block again (`Hi-Lo` covers 3 instructions) and rerun the Python checks.
- [x] **Keep a loop-carried counter Var in a register**: nyanjit found the budget Var already in a register in every hot region (fib, qsort, fnv, memcpy, strlen, sieve); see the journal. Follow-ups on our side are under Performance.
- [x] **Measure nyanjit's `compile.Func.LateBlockSearchDepth` and the 16-byte loop alignment default** when they land; NyanVM keeps `LoopAlignment` 64 for regions until then.
- [ ] **Region compiles are about half of startup compile time** (edge state transfer), in nyanjit's TODO.

## Performance (2026-12-11, paused by the user)

- [ ] **fork + exit + wait is about 2x native** (115-135 us vs 60 us): gVisor's memory manager, with stock gVisor.
- [ ] **Interpreter pre-decoding**: decoding blocks once into a compact form, as unkernel's emulator does; perhaps 1-2 ms off the busybox script.
- [ ] **Count the region budget less often**: the remaining cost is a `subs` + `b.eq` per loop header and the register it holds (nyanjit's run, budget off: fib -7%, qsort -2.5%); fib's very short loop pays most. For example count once per N iterations, or only at outermost headers.
- [ ] **Hold a region's fault state in one cold Var or a memory block**: the three fault Vars (faultPC, faultA, faultWr, set in ~86 cold fault stubs of qsort's 168-block region 0x401e70) outweigh the budget for nyanjit's 20 pinnable registers, which spills the budget there.
