# NyanVM Development Journal

Append-only working log. New entries go at the **end** of the file, under a `## YYYY-MM-DD — <short title>` heading. Do not edit or delete existing sections; the `reconcile-journal-ltm` skill is the only sanctioned remover, and only for entries already consolidated into `.agents/docs/LTM/`.

What belongs here:

- design decisions and the alternatives you rejected, with the reason
- bug classes found, and which test layer did or did not catch them
- benchmark results, before and after
- peer code review findings and their resolution
- anything a future agent would otherwise have to rediscover

What does not belong here: routine "ran the gate, it passed" notes, and open follow-ups (those go to `TODO.md`).

Entries accumulate until `good-sleep` distills them into topic documents under `.agents/docs/LTM/`, at which point a `## LTM Consolidation Record` section records the mapping.

---

## 2026-12-11 — Performance state before the journal, and what did not work

The journal starts after two days of work (commits from 37c3f47 to 0f71501). This entry records what a future agent would otherwise rediscover.

Measured on idle Cortex-X925 cores, interleaved (see `nyanvm-bench`):

| Workload | Start of 2026-12-10 | Before this journal | Native | unkernel |
|----------|---------------------|---------------------|--------|----------|
| busybox script, end to end | 140 ms | 13.8 ms | | 297 ms |
| fork + exit + wait | 315 us | 115-135 us | ~60 us | 57 us |
| getppid | | 79-82 ns | 96 ns | 172 ns |
| read 64 bytes of /dev/zero | | 226 ns | 114 ns | 172 ns |
| pipe write + read | | 443 ns | 286 ns | 482 ns |

The remaining fork gap is gVisor's memory manager (copy-on-write is used); per-process gVisor initialization costs about 2.4 ms.

Experiments rejected, with the reason:

- **Checking a run flag in the CPU struct on back edges** instead of a budget: strlen +38%, because the backend spilled the cpu parameter around the loop.
- **Prefilling the child's page tables at fork**: slower; finding the goroutine id through `runtime.Stack` cost more than the faults it saved, and the extra mmaps outweighed the faults.
- **Unmapping on mprotect, and MAP_POPULATE**: no gain.
- **Re-emitting CPU-field addresses next to each access** (`near`) was needed while nyanjit did not fold non-adjacent constant adds; it hurt memcpy through code layout until regions got 64-byte loop alignment. Both workarounds were dropped once nyanjit folded the adds and skipped padding in loop-free functions (b410962): generated code was identical without them.
- **A smaller per-thread L1 translation cache** (below 4096 entries): no gain.

Tier thresholds were tuned twice. After nyanjit's cheaper small-function compiles and self-counting first-tier blocks, the busybox script took 17.8 ms at `InterpretLimit` 128 and 13.8 ms at 512, no less above, while single-run compute (fib, qsort) slowed past 1024. `HotThreshold` stayed 4096: 16384 or more saved under 1 ms on the script and slowed single runs.

Self-counting first-tier blocks (be13e6f) cut dispatch-loop entries in the script from 106,000 to 2,800 without changing its time: the round trips had been cheap. Kept as the standard design.

## 2026-12-11 — Lazy CCMP flags, and flag liveness that reads beyond the translation

qsort's hot loop built a packed NZCV word every iteration. Two causes, both fixed in 0f71501:

- CCMP/CCMN materialized the compare's flags and a select. They now stay lazy (`flagsCond`): a following condition is a predicate on the old flags and the compare, built only on demand.
- Flag liveness at exits only scanned straight-line successor code. It now follows B and both ways of CBZ/CBNZ/TBZ/TBNZ, within a budget of 32 instructions and depth 3.

Bug class found while doing so: **a translation that depends on guest code outside its translated ranges**. Liveness reads successor code, and the shared cross-process cache validated only the translated ranges: another binary with the same block bytes but different successors could reuse a translation whose flags were wrongly assumed dead. Pre-existing with the straight-line scan, wider with branch following. Fixed by recording every word read (`Block.deps`) and checking it in `Block.matches`. No test layer caught it; it was found by review of the change.

Results (steady state, interleaved): sieve 16.1 to 12.5 ms, qsort 36.5 to 35.1 ms; single run sieve 17.7 to 14.1 ms; `TestCodeQuality` 5918 to 5785 host instructions; startup unchanged.

Test gap closed: the differential tests ran one instruction at a time, so flag state carried between instructions was never checked against the CPU. `TestDiffFlagSequences` runs 2000 random compare/CCMP/select chains; it was shown to fail with a deliberately wrong CCMP rule.

## 2026-12-11 — Region budget at loop headers

After nyanjit's B3 round (back edges store one Var instead of ten), nyanjit measured that our budget block cost about 5% of qsort. Every back edge went through an out-of-line stub that decremented the budget Var and jumped back.

Measured upper bound with no budget at all (unsafe): qsort 35.0 to 32.7 ms, fib 3.5 to 3.2, memcpy 6.9 to 6.5, sieve 12.5 to 11.8. A load-and-test of `cpu.Chain` instead of a counter (no store) barely helped: the cost was mostly the stub's extra jumps, not the store.

Decision (5ca96bc): loop headers (targets of direct branches from blocks at or after them) count the budget inline on entry, and back edges to them jump straight there; indirect back edges keep the stub, so every iteration is still counted. qsort 35.0 to 33.9 ms, fnv 18.2 to 17.7, fib 3.5 to 3.4; `TestCodeQuality` 5677 to 5620. The remaining 3-6% is the budget Var living in a stack slot (load, subtract, store per iteration); asked nyanjit to keep such a loop counter in a register.

Pitfall found: the region emitter ran its deferred cold blocks with `range k.colds`, which does not see colds appended while running them (the new budget exit is added from inside a stub's cold). Changed to an index loop.

## 2026-12-11 — Python 3.14 from python:3.14-trixie

Goal: an interactive Python REPL from the stock image. Commits 9806256 and 6bc6e18.

Finding the work: running the guest surfaces one SIGILL per run. `TestScanELF` (`bt/scan_test.go`) scans the executable sections of the program and its libraries for encodings the translator rejects. Over 98 files of the image, the list was dominated by AES, SHA, PMULL and CRC32, which the guest never runs because AT_HWCAP is masked; the real work was baseline NEON.

Added to the translator: ADDHN/SUBHN/RADDHN/RSUBHN, SSHL/USHL (vector, per lane in scalars), DUP (element, scalar). Added to the interpreter, which `Emulate` now falls back to for register-only instructions: TBL/TBX (1-4 registers), vector FADD/FSUB/FMUL/FDIV and FMUL by element, fixed-point conversions, FCVT between half, single and double, SLI/SRI, vector RBIT, scalar SSHL/USHL, long multiplies. Rejected for TBL: storing table registers to the CPU struct and loading bytes by index in IR, because the V registers may live in IR values; asked nyanjit for a dynamic shuffle instead.

Bug class: **Go may swap the operands of a commutative float operation**, which changes which NaN ARM returns when both are NaN (the first operand's). The existing scalar `fpArith` had it too; the differential test caught it only when new patterns shifted the random stream and produced two NaN operands. Fixed with explicit NaN processing (`fpNaNs`).

Bug class: **the backend refusing a valid program**. glibc's malloc compares with 1<<63; nyanjit fails to encode any 64-bit compare against that constant ("invalid instruction operand", reported as a backend limit, so our retry-smaller path did not apply) and the task died. Now any refused translation is narrowed to the one instruction, which goes to `Emulate`. Reported to nyanjit with the reproducer; their fix round covers every site that negates or complements an immediate. Pitfall: the narrowing then hid the failure in a standalone translation harness (it returned a shorter block without error), so a probe that only checks the error says nothing; check how much the block covers (`Hi-Lo`).

Guest system work: loopback netstack (AF_INET was unsupported), a terminal on stdin imported as console and controlling terminal (Python saw no tty and waited for a script), and default `/etc/hosts` (docker export leaves it empty, so localhost did not resolve).

Checked: 59 stdlib modules import; hashlib, zlib, sqlite3, decimal, threads, subprocess, ctypes with callbacks, multiprocessing with forkserver, fork and spawn, asyncio, a loopback HTTP server, UDP over IPv6, getaddrinfo. A test script without an `if __name__ == "__main__":` guard broke multiprocessing; that was the script, not nyanvm (3.14 defaults to forkserver).

Startup: about 1.8 s and 1.3 GB RSS, nearly all of it copying the 1.2 GB image into the in-memory root.

## 2026-12-11 — Booting OCI images directly

`nyanvm -image REF` (9eb5a26) runs a container image without `docker export`.

Decisions:

- **go-containerregistry** for registries, OCI layouts and archives, and layer flattening (`mutate.Extract`, whiteouts applied). Rejected writing an OCI client: registry auth, index platform selection and both archive formats are already solved there.
- **Apply the flattened layer stream straight into the guest's tmpfs** (`vm/tar.go`) rather than extracting on the host: no host disk, ownership and setuid bits survive without host privileges. The cost is that the whole image is read into memory before the guest starts (Python: about 2.4 s); serving layers lazily is the follow-up.
- **docker run semantics**: arguments replace Cmd and keep the entrypoint; `-entrypoint` drops Cmd; image Env, then `TERM` from a terminal, then `-e`; image WorkingDir and User, overridden by `-w`, `-u`. Users and groups are looked up in the guest's own passwd and group files, the primary group included among the supplementary groups (as Docker does; the first test run expected it and caught the omission).
- `vm.Process` takes a tar stream (`RootTar`) and a `User` string, so `vm` does not depend on the image library.

Bug class: **an unwritable layer cache produced a short root filesystem silently**. With the cache under a directory that could not be created, go-containerregistry's cache yielded truncated layers without an error, and the guest failed later with "sh not found in PATH". Now the cache directory is created first and caching is skipped with a warning if that fails. The cache base is `$XDG_CACHE_HOME/nyanvm`, falling back to `~/.cache/nyanvm` when it is unset or relative (d871e46); `os.UserCacheDir` failed on a relative value, which had turned caching off.

Checked: `docker save` output (an OCI layout with manifest.json), an extracted layout, a pure OCI archive and registry pulls (busybox, alpine 3.22 with musl, python 3.14) boot; setuid bits, sticky `/tmp`, hard links, `-u nobody`, and the default command opening the REPL on a terminal. `TestOCIImage` builds a two-layer layout with a whiteout, hard and symbolic links and a named user.

## 2026-12-11 — Adopting the agent harness from nyanjit

Adopted nyanjit's agent harness: `AGENTS.md` (with `CLAUDE.md` linked to it), this journal, LTM under `.agents/docs/LTM/`, `TODO.md`, `.agents-workspace/tmp` for scratch files, and the memory skills (`good-sleep`, `deep-sleep`, `reconcile-journal-ltm`, `distill-memories`), adapted to nyanvm's packages and documents.

Not adopted: nyanjit's API approval rule (nyanvm is an application; its exported identifiers are internal to it), `FORMS.md` and the QEMU, jitbench, review and security skills, which are specific to a compiler with six targets. Added nyanvm's own: `nyanvm-bench` (pinned, interleaved A/B on the shared host, with `ab.sh`) and `nyanvm-guest-bringup` (the workflow above). The project's standing constraints, previously only in agent memory, are now rules in `AGENTS.md`: stock gVisor, nyanjit as a separate project reached through its IR and its maintainers, LGPL tools kept outside, guest CPU features masked to what the translator implements.

`AGENTS.md` adopts nyanjit's "commit only when the user asks". Commits until now were made as work landed.

## 2026-12-11 — Commits land with the work

The user chose to keep committing as work lands rather than nyanjit's "commit only when the user asks": `AGENTS.md` now says to commit finished, tested work as it lands, one change per commit, and never failing tests, scratch files or other people's uncommitted edits.

## 2026-12-11 — Project direction, from agent memory (decided 2026-12-10)

Carried over from the agent's memory notes, which predate this journal.

nyanvm was first planned as a Go kernel core plus LKL (Linux as a library, compiled with nyancc) for the network stack. That was dropped on 2026-12-10 in two steps:

1. **No real Linux kernel.** gVisor's Sentry is the kernel: it already has tasks, mm with copy-on-write fork, signals, the VFS and a network stack. Guest code runs through a nyanjit binary translator exposed to the Sentry as a platform (`platform/nyanjit`). Rejected: LKL and nyancc kernel builds, a hand-written Go kernel, ptrace or seccomp traps (the translated code traps system calls itself).
2. **gVisor as building blocks, not as a front end.** nyanvm boots the Sentry in its own process (`vm`: `kernel.Init`, a tmpfs root, `fdimport`, `CreateProcess`) instead of going through runsc. runsc's sandbox needs user namespaces, which this host's AppArmor blocks, and the user wants a self-contained process with no privileged host setup (no AppArmor profiles, sysctls or sudo).

gVisor must come from its `go` branch: pseudo-versions of the Bazel tree do not build with `go build`. The module is pinned at `gvisor.dev/gvisor v0.0.0-20261209223726-07146f5c39c0`.

## 2026-12-11 — nyanvm drives nyanjit, from agent memory (decided 2026-12-10)

When translated code ran 2-8x slower than native, a same-ISA rewriter that would copy most guest instructions verbatim and bypass nyanjit's IR was proposed and rejected by the user: nyanvm keeps lifting through the IR and lets nyanjit improve its backend; that is part of what the project is for. Backend inefficiencies become concrete, reproducible reports to the nyanjit session (listing addresses, `TestCodeQuality` deltas, captured raw IR), and nyanvm adopts the fixes when they land. That loop produced, among others: constant-offset folding into loads and stores, cheaper small-function compiles, back edges carrying one store instead of ten (B3), single-bit branches as TBZ/TBNZ, and the fix round for compares against 1<<63.

A related rule from 2026-12-11: nyanvm's agents never modify nyanjit or run commands there; reading it needs the user's request (now in `AGENTS.md`).

## 2026-12-11 — Guest test binaries and host limits, from agent memory

Guest test programs in `e2e/` are static nolibc binaries built with the host gcc (the host is arm64, so the same binary also runs natively for comparison):

```sh
gcc -static -nostdlib -ffreestanding -fno-stack-protector -mgeneral-regs-only -mno-outline-atomics \
    -I testdata/nolibc -include nolibc.h prog.c -o prog -lgcc
```

- `-mno-outline-atomics`: Ubuntu's gcc defaults to outline atomics, whose libgcc initializer calls `getauxval`, which nolibc lacks.
- `-mgeneral-regs-only`: kept from before the translator implemented Advanced SIMD, so these tests stay integer-only (libgcc's popcount still uses SIMD).

Host limits that shaped the design: unprivileged user namespaces are blocked (AppArmor), and there is no passwordless sudo. Anything that needs either (runsc's sandbox, rootless container tools, `unshare`) is out.

## 2026-12-11 — Benchmarking on a busy heterogeneous host, from agent memory

The host has 20 cores: Cortex-X925 (CPUs 5-9 and 15-19, 3.9 GHz) and slower Cortex-A725 (0-4, 10-14), and other projects' load runs on it. Unpinned startup timings came out about 1.5x inflated (a busybox script: 0.43 and 0.28 s unpinned against 0.28 and 0.19 s pinned), and core choice or load can fake a regression or a gain.

Method since then, now the `nyanvm-bench` skill: sample per-core load from `/proc/stat`, pin to the two idlest X925 cores with `taskset`, interleave the A and B binaries run by run, report medians with ranges (or minimum and median for startup).

## 2026-12-11 — Naming undecoded instructions with raptormark's decode-oracle, from agent memory

`../raptormark/tools/decode-oracle` is a separate, standard-library-only Go module that matches aarch64 encodings against QEMU's decodetree tables (`a64.decode`, `sve.decode`) and names them, with operand fields and fixed masks. It is LGPL-2.1-or-later on purpose: a developer tool, run from its own directory, never imported or linked into nyanvm:

```sh
cd ../raptormark/tools/decode-oracle && GOWORK=off go run ./cmd/decode-report -log FILE   # also -enc 0x..., -corpus ELF
```

`NYANVM_INTERPLOG=FILE` makes nyanvm write the instructions the interpreter declined in the `[ecv-undecoded] vma= enc= fn=` format that `-log` reads: the interpreter's coverage worklist, ranked by frequency. `TestScanELF` does the static counterpart for the translator, naming encodings with `golang.org/x/arch`.

## 2026-12-11 — Translator design decisions of 2026-12-10, from the session record

These were made before the journal existed; recorded here with the alternatives rejected.

- **Raw IR instead of nyanjit's Builder** (`bt/irb.go`): nyanvm emits `ir.Program` directly (emission-order layout, branch/jump fusion, fault maps, root Vars, pooled buffers). The Builder's convenience layers cost compile time that dominates startup for code that runs briefly. Non-vector code is compiled as it is emitted (`compile.Stream`); code with vector operations is sealed and lowered whole, since a baseline Stream scalarizes vectors.
- **Hardware faults instead of software access checks** (`hwfault`): guest loads and stores run unchecked against the guest window; a SIGSEGV/SIGBUS handler finds the faulting host PC in nyanjit's fault tables and recovers the guest state. The handler keeps a page directory with append-only per-page lists of tables. Bug class: binding several translations at once (`BindAll`) put more than one table on a page, breaking the original one-table-per-page assumption; found when unconditional-successor batching landed, fixed with the per-page lists. An earlier bug: the probe used to test recovery left garbage in R9/R16, zeroed now.
- **Batching unconditional successors**: a translation also compiles the blocks it falls or jumps into unconditionally and binds them with one write-to-execute transition. nyanjit's later `execution.Batch` costs the same as `BindAll`, and a first-tier miss must run its block at once, so nyanvm stays on `BindAll`.
- **An interpreter as tier 0**: shell-style code runs most blocks a few times, and compiling a small function cost about 24 us, so a busybox script spent most of its time compiling. The interpreter runs code until it has been entered `InterpretLimit` times, continuing across cold blocks without returning to the dispatch loop.
- **Platform**: lazy FP/SIMD state (`PullFullState`, `FullStateChanged`: the Sentry copies vector registers only when it needs them), address-space I/O for the Sentry's copy-in/out through `safecopy` on the guest window, and an atomic kick plus zeroed chain budget for `Interrupt` instead of `interrupt.Forwarder`.
- **GOGC 200** by default (unless `GOGC` is set): translation and the Sentry allocate briskly; collecting at twice the live heap made fork about 12% faster for about 6 MB more memory.
- **mm.Space**: a 512 GiB guest window with a permission table that tracks dirty ranges, and recycled reservations, so a new address space (every fork) does not map and clear a fresh table.

## 2026-12-11 — The product name is NyanVM

The user set the product name: **NyanVM** in prose, as nyanjit's documents say NyanJIT. `nyanvm` stays for the command, the Go module (`github.com/nyanjit/nyanvm`) and package paths, file and skill names, `NYANVM_*` variables and the guest hostname. `README.md`, `AGENTS.md` (which now states the rule), `TODO.md`, `ARCHITECTURE.md`, the LTM index and the skills were updated; existing journal entries keep their wording (append-only), and Go comments were left as they are.

The user also squashed the history into one commit (4f85e0b), so the commit hashes cited by earlier entries no longer resolve; the entries' content stands.

## 2026-12-11 — nyanjit 7dae1fa: narrowing casts, late blocks, default loop alignment

Adopted nyanjit main at 7dae1fa (no NyanVM change needed for the first two). `TestCodeQuality` went from 5620 to 5459 host instructions (10.70 per guest instruction), mostly from narrowing casts: a `CastUnsigned(x, 32)` feeding a 32-bit compare or arithmetic is now free and casts of constants fold. nyanjit measured fnv 18.2 to 14.7 ms on our earlier tree; not re-measured here while performance work is paused. All tests pass with and without the interpreter.

`compile.Func.LateBlockSearchDepth` (allocating a block entered only from a later block after that predecessor): measured by code size only, 5459 host instructions at depths 0 to 4 and 5452 at 8. Not adopted: too small to justify a knob.

Loop alignment: nyanjit now reads `TargetSpec.LoopAlignment` 0 as its default (16 bytes) and 1 as none. NyanVM sets 64 explicitly, so regions are unchanged, but `NYANVM_LOOPALIGN=0` would silently have meant 16; it now maps to 1 (none), keeping its meaning. nyanjit noted that on the X925 loop headers at 4 mod 8 run fastest, which no 16-byte multiple reaches (memcpy +1-2% at 16 against none).

## 2026-12-11 — nyanjit fixed compares against 1<<63

nyanjit 711c2cd (main 7fa2c9b): the arm64 baseline engine negated a compare immediate to try CMN, and -MinInt64 is MinInt64, so the value form (a cset, or a compare value feeding a branch) emitted an immediate the encoder rejects; the immediate now stays in a register. They audited every immediate negation site on six targets and both pipelines, and an invalid encoder operand is now an internal error rather than "exceeds backend limits".

Checked here: `TestDiffCompareConstant` logs no refused translation under `NYANVM_DEBUG` (its sequences translate as one block again), all tests pass with and without the interpreter, and the Python sweep on `python:3.14-trixie` passes all 21 checks with no refused translation. The narrowing fallback in `compileBlock` stays: it is what keeps a guest running through the next backend bug.

## 2026-12-11 — The region budget is already in a register

nyanjit checked our request to keep the budget Var in a register (NyanVM HEAD, nyanjit 7fa2c9b): in every hot region it already is (fib 0x4009b0: `movz x8, #0x4000` at entry, `subs x8, x8, #1; b.eq` per loop header; qsort 0x401de0 in x13; likewise fnv, memcpy, strlen, sieve). The earlier "load, subtract, store per iteration" reading predated nyanjit's B3 round. With `countBudget` disabled they measured fib 4.1 to 3.8 ms (-7%) and qsort 59.7 to 58.2 ms (-2.5%, their machine and method): what remains is the `subs` + `b.eq` pair per header and the register it occupies, which only counting less often can reduce.

The budget spills only in four lukewarm qsort regions. In the 168-block one (0x401e70, about 2% of samples) the three fault Vars (faultPC, faultA, faultWr, set in about 86 cold fault stubs) outweigh it for the 20 pinnable registers; in the 77-, 36- and 42-block ones the budget sits in recursion-entry blocks with no loop, below nyanjit's pin threshold. A selection change nyanjit tried moved nothing (qsort 59.8 vs 59.8 ms) and was not kept. Both levers are on our side and wait in `TODO.md` while performance work is paused.

## 2026-12-11 — Native Darwin feasibility

`GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build ./cmd/nyanvm` stops in the pinned upstream gVisor module. `pkg/rawfile` and `pkg/fdnotifier` have no Darwin buildable files. The paths go through Sentry kernel initialization and `hostmm`, even with NyanVM's own execution platform. `vm.Boot` also uses gVisor's Linux-only memfd and host FD imports. Replacing NyanVM's `platform.Platform` alone cannot make the stock Sentry portable.

The user requires a native macOS process. Running NyanVM inside a Linux VM would still make it a Linux process. [gvx](https://github.com/gfire-sigs/gvx) and [gvisor-macos](https://github.com/killvxk/gvisor-macos/blob/master/README-MACOS.md) port Sentry internals and use Hypervisor.framework for guest execution. Using either as a reference for NyanVM would still require integrating the translator and adapting its host memory and fault handling. The translation platform depends on fixed file mappings in `mm.Space` at the 4 KiB guest page granularity and Linux signal context layout in `hwfault`. Apple Silicon uses 16 KiB host pages. A direct mapping cannot represent four independently mapped 4 KiB guest pages within one 16 KiB host page.

## 2026-12-11 — Darwin host adapters for the embedded Sentry

The user allowed a Darwin fork of the Sentry's host-dependent code. The build script applies the patch to the module pinned by go.mod in a private build directory. An alternate modfile keeps the regular Linux dependency on upstream gVisor. The patch uses native backing files, kqueue, Darwin signal contexts, and host clock and terminal APIs. Linux-only features outside NyanVM's execution path, such as external eventfd sharing and the file-server channels, have no Darwin host implementation.

Darwin guests use 16 KiB pages. Preserving independently remappable 4 KiB pages on a 16 KiB host would require changing the translator's direct memory addressing. Matching the host granularity preserves shared file mappings and lets the Sentry continue to own page permissions and copy-on-write. ARM64 ADRP decoding still uses 4 KiB architectural pages. Darwin clears the permission table in place since its MADV_DONTNEED does not guarantee zeroes.

The normal Linux test suite and compiled-tier tests passed. The clean Darwin build and fault and memory test binaries linked as arm64 Mach-O. A scratch Linux build with both the Sentry and translator set to 16 KiB guest pages passed the memory and end-to-end suites and ran a local Alpine image with the default settings and with NYANVM_INTERP=0. A deliberately wrong backing-file offset failed the new mapping regression test. This host cannot execute the Mach-O binaries.

## 2026-12-11 — Darwin port work summary and maintenance lessons

**Work summary.** The feasibility investigation is in `e68b166` and the experimental port is in `ae6d41a`. The Darwin build uses an isolated patch against the Sentry version in `go.mod`. It retains the NyanVM interpreter and nyanjit translation tiers. The work added host adapters for shared backing files, descriptor readiness and console I/O, clock sampling, and fault recovery. `scripts/build-darwin.sh` builds an arm64 Mach-O from a clean copy of the pinned module. The regular Linux build still resolves upstream gVisor.

**Findings.**

- Trace build reachability and runtime reachability separately. `rawfile` was one of the first Darwin compile failures because `hostmm` imports it through `eventfd` for cgroup memory-pressure notifications. NyanVM leaves that notification option off. The imported stdio descriptors and the Sentry's two backing files are on the normal execution path. `safecopy` installs its handlers at package initialization, before `vm.Boot`, so `NYANVM_ASIO=0` cannot bypass the Darwin handler requirement.
- Host API names can match while their values or layouts differ. For example, Darwin and Linux have different values for `AF_INET6`, `O_NONBLOCK`, and `EAGAIN`. Decode guest socket arguments with the Linux ABI, translate imported descriptor flags and terminal settings at the host boundary, and recognize native would-block errors before putting a guest thread to sleep.
- Keep the page-size assumptions local to their purpose. The direct-mapped guest window and Sentry must agree on the guest page size (16 KiB on Apple Silicon). The AArch64 `ADRP` instruction still uses a 4 KiB unit. The fault-table index groups instruction addresses independently of both. Tests that protect an actual host mapping use `os.Getpagesize()`. Darwin's `MADV_DONTNEED` does not establish a zeroed permission table, so that table is cleared in place.

**Verification lessons.**

- For a Sentry update, exercise the Darwin build script against the freshly resolved module. A successful build against an already edited scratch copy leaves patch applicability undetermined. The first cross-build diagnostics show the earliest failing dependencies. Repeat the build as each layer compiles to see callers that were previously hidden.
- The Linux tests with a scratch 16 KiB overlay exercised the guest mapping and loader contract independently of macOS host behavior. Both `./mm` and `./e2e` passed, and a local Alpine image ran with the default settings and `NYANVM_INTERP=0`. The mapping test was also checked against an intentional offset bug. It caught a read from the wrong file page.
- The stock Linux suites passed and the Darwin command and test binaries linked as arm64 Mach-O. That proves buildability. Signal-context rewriting and chaining, descriptor wakeups, and console behavior require native execution to validate. The remaining Apple Silicon verification is tracked in `TODO.md`.

## 2026-12-11 — Script-free Go module consumption on Darwin

A shim at the NyanVM boundary can choose the Sentry package graph with Go build constraints. It cannot substitute for Linux-only code inside already-imported upstream Sentry packages. The workable module layout keeps the shim in NyanVM and gives the patched Sentry its own import identity. A release of `github.com/nyanjit/nyanvm/sentry` can live on a dedicated branch of the same repository with the version tag prefix `sentry/v`. The main module can then use stock `gvisor.dev/gvisor` on Linux and import the Sentry submodule on Darwin. Go downloads both as ordinary dependencies, so consumers need neither a patch command nor `-overlay`.

In a scratch prototype, a local Go module proxy served the independently named Sentry and a NyanVM module whose Sentry glue used build constraints. Versioned `go install` from outside any checkout worked for both arm64 targets once the test proxy supplied the missing nyanjit backend tag. Go build metadata showed upstream `gvisor.dev/gvisor` in the Linux ELF and `github.com/nyanjit/nyanvm/sentry` in the Darwin Mach-O. The local test did not publish either module or establish native execution on macOS.

The actual published nyanjit manifest at `v0.0.0-20261211102319-7fa2c9b1bc05` requires `github.com/nyanjit/nyanjit/backend@v0.0.0` and maps it to its sibling directory using `replace`. Consumers ignore dependency replacements. From an empty directory, versioned `go install` failed with `unknown revision backend/v0.0.0` even with both nyanjit modules pinned directly to the available commit. Test release candidates from a clean consumer module or empty directory, since a checkout can mask missing versions with its replacements.

## 2026-12-11 — Sentry source stays outside the NyanVM repository

The user prefers to keep patched Sentry source outside this repository. This supersedes the same-repository submodule and release-branch design in the preceding entry. The local install experiment established that build-tagged Go integration can select a Darwin-capable Sentry distributed as a normal dependency. The Sentry source for that dependency belongs in upstream gVisor or a separately maintained repository.

## 2026-12-11 — Limit the Darwin Sentry fork to affected packages

The Darwin build now compares the stock and patched package files selected by Go for darwin/arm64. It forks packages with different sources and their transitive importers so all references use consistent Go type identities. It also moves upstream internal packages when Go's import visibility would prevent a relocated package from using them. Compatible packages are imported at their upstream paths. The script stages the fork outside the tracked tree and can export it as a standalone Go module with an upstream gVisor dependency.

The first package split kept 50 of 181 gVisor packages upstream. Two patches had unusually broad import reach. NyanVM now determines the Darwin guest HWCAP itself, which lets stock cpuid serve the rest of the graph. Stock hostarch already detects the 16 KiB runtime page size, and the patched page-size validator had no caller on the NyanVM path. Removing those changes raised stock reuse to 98 packages, leaving 83 in the fork, of which 31 have Darwin source changes. The export is about 9.6 MiB against 29 MiB for the complete pinned upstream module.

The Darwin command linked as arm64 Mach-O and its module metadata contains both the reduced fork and the pinned upstream gVisor. The exported fork built independently with its own go.mod. Both Linux suites passed, including the compiled tiers with the interpreter disabled. Native execution on Apple Silicon still needs verification.
