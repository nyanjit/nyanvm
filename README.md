# NyanVM

NyanVM runs unmodified arm64 Linux programs and OCI container images inside a single, unprivileged Go process.

- **The kernel is gVisor's Sentry**, embedded as a library and used as is: processes, memory with copy-on-write fork, signals, the VFS, pipes, sockets and a network stack. There is no runsc, no sandbox setup, and no need for user namespaces, root or KVM.
- **Guest code is binary-translated**, arm64 to arm64, through [nyanjit](https://nyanjit.github.io/nyanjit/)'s IR. Guest system calls are trapped by the translated code itself and handled by the Sentry.

```console
$ nyanvm -image python:3.14-trixie
Python 3.14.11 (main, Dec  8 2026, 22:17:07) [GCC 14.2.0] on linux
Type "help", "copyright", "credits" or "license" for more information.
>>>
```

## Requirements

- A linux/arm64 host, or an Apple Silicon Mac for the experimental darwin/arm64 build. Guests are linux/arm64.
- Go 1.27.4.
- A checkout of nyanjit next to this one (`../nyanjit`): `go.mod` replaces `github.com/nyanjit/nyanjit` and its `backend` module with it.
- For the end-to-end tests: gcc, and a static busybox at `/usr/bin/busybox` for the shell tests.

## Building

```sh
go build ./cmd/nyanvm
```

For a native Apple Silicon executable, run `./scripts/build-darwin.sh`. It builds `bin/nyanvm-darwin-arm64` on Linux or macOS with Go and `patch`. It prepares a temporary Darwin Sentry fork and imports compatible packages from the pinned upstream gVisor module. See [Darwin build notes](./darwin/README.md).

## Running

Run a program from a host directory, which is copied into the guest's root:

```sh
nyanvm -root ./rootfs /bin/sh -c 'echo hello'
```

Or boot a container image:

```sh
nyanvm -image python:3.14-trixie                       # pulled from a registry; runs the image's command
nyanvm -image alpine:3.22 -- sh -c 'cat /etc/os-release'
nyanvm -image oci:./layout                             # an OCI image layout directory
nyanvm -image oci-archive:./image.tar                  # an OCI image layout in a tar archive
nyanvm -image docker-archive:./saved.tar               # docker save's output
nyanvm -image ./saved.tar                              # a path: the kind is detected
```

Registry images are pulled for linux/arm64 with your Docker credentials, and their layers are cached under `$XDG_CACHE_HOME/nyanvm` (`~/.cache/nyanvm` when `XDG_CACHE_HOME` is unset).

An image runs as `docker run` would run it: the entrypoint followed by the command, where arguments after the image replace the command; the image's environment, working directory and user. Users and groups are looked up in the image's own `/etc/passwd` and `/etc/group`, and program names without a slash are found in the image's `PATH`.

| Flag | Meaning |
|------|---------|
| `-root DIR` | Copy a host directory into the guest's `/` |
| `-image REF` | Boot from a container image (forms above) |
| `-e KEY=VALUE` | Add or replace an environment variable (repeatable) |
| `-u USER[:GROUP]` | Run as this user, by name or number (default: the image's, or root) |
| `-w DIR` | Working directory (default: the image's, or `/`) |
| `-entrypoint PROGRAM` | Replace the image's entrypoint; the image's command is dropped |
| `-cache DIR` | Where pulled layers are cached |
| `-cpuprofile FILE`, `-memprofile FILE` | Profile NyanVM itself |

When stdin is a terminal, it becomes the guest's console and controlling terminal, and `TERM` is passed through, so interactive programs (shells, Python's REPL) work as they do natively. The exit status is the guest's, or 128 plus the signal that killed it.

## What the guest gets

- `/proc`, `/sys`, `/dev` and `/dev/pts`; an in-memory root filesystem.
- Networking on a loopback interface only (`lo`: 127.0.0.1/8 and ::1/128): local TCP, UDP and Unix sockets work; nothing reaches the host network.
- `/etc/hosts` and `/etc/hostname` (hostname `nyanvm`) when the image leaves them empty, as container runtimes provide them.
- CPU features: FP, Advanced SIMD and LSE atomics. AT_HWCAP advertises only what the translator implements, so libraries pick code paths that run (OpenSSL, for example, uses its NEON code rather than the AES and SHA instructions).

Known to run: busybox and Alpine (musl) shells and tools; Debian trixie's Python 3.14 (the interactive REPL, the standard library's C extensions, threads, subprocess, multiprocessing with fork, forkserver and spawn, asyncio, sqlite3, ssl, ctypes, a local HTTP server); static glibc programs.

## Performance

Measured on Cortex-X925 cores of a shared host, pinned and with the compared binaries interleaved (2026-12-11).

Startup and system calls, against native and against [unkernel](https://github.com/pithings/unkernel):

| | NyanVM | Native | unkernel |
|-|--------|--------|----------|
| A busybox shell script, end to end | 13.8 ms | | 297 ms |
| fork + exit + wait | 115-135 us | ~60 us | 57 us |
| getppid | 79-82 ns | 96 ns | 172 ns |
| read 64 bytes of /dev/zero | 226 ns | 114 ns | 172 ns |
| pipe write + read | 443 ns | 286 ns | 482 ns |

CPU-bound guest code, steady state (`testdata/bench/bench.c`, best of five repeats, translation warm): fib 3.4 ms, fnv 17.7 ms, memcpy 6.9 ms, strlen 9.0 ms, sieve 12.5 ms, qsort 33.9 ms.

Booting `python:3.14-trixie` takes about 2.4 s and 1.3 GB of memory, nearly all of it writing the 1.2 GB image into the in-memory root; serving layers lazily is planned.

## How it works

Guest code goes through three tiers. It is interpreted for its first 512 entries; then compiled as single blocks by nyanjit's baseline engine, which count their own entries; then, after 4096 entries, recompiled as regions of up to 16 blocks that keep guest registers in compiler variables and run loops without leaving translated code. Translations are shared between processes (validated by their code bytes), guest memory faults are recovered from hardware faults through nyanjit's fault tables, and instructions neither tier compiles are emulated in Go. See [.agents/docs/ARCHITECTURE.md](./.agents/docs/ARCHITECTURE.md) for the details and invariants.

| Package | Role |
|---------|------|
| `cmd/nyanvm` | The command line |
| `vm` | Boots the Sentry and runs a process: root filesystem, console, credentials, networking |
| `image` | Opens and flattens OCI images |
| `platform/nyanjit` | The gVisor platform: address spaces, the dispatch loop, interrupts, signals |
| `bt` | The translator, the interpreter and the translation caches |
| `mm` | The guest address window and its permission table |
| `hwfault` | Recovering guest faults from SIGSEGV and SIGBUS in translated code |

## Debugging

| Variable | Effect |
|----------|--------|
| `NYANVM_DEBUG=1` | Log faults, SIGILLs (with the instruction), refused translations and promotions |
| `NYANVM_INTERP=N` | Interpret code for its first N entries (default 512; 0 disables the interpreter) |
| `NYANVM_HOT=N` | Promote compiled blocks to regions after N entries (default 4096) |
| `NYANVM_REGIONS=0` | Never build regions |
| `NYANVM_LISTING=HEXPC` or `regions` | Print the host code of the translation at a guest PC, or of every region |
| `NYANVM_PERFMAP=1` | Write `/tmp/perf-PID.map` so that `perf report` names translated code |
| `NYANVM_INTERPLOG=FILE` | Record the instructions the interpreter declined |

## Tests

```sh
go test ./...
NYANVM_INTERP=0 go test ./bt ./e2e      # the compiled tiers without the interpreter
```

The differential tests in `bt` run random instruction encodings and states natively and on both tiers and compare the results, so they need an arm64 host. `SCAN="file ..." go test -v -run TestScanELF ./bt` lists the instructions in ELF files that the translator does not support.

## Status and limits

- linux/arm64 guests. Native darwin/arm64 support is experimental and currently cross-build verified.
- The whole image is copied into memory at boot.
- No volumes, bind mounts or published ports; networking is loopback-only.
- Some NEON instructions (table lookups, shift-and-insert, long multiplies) are emulated one at a time, which makes code that relies on them, such as OpenSSL's NEON crypto, slow.
- Open work is tracked in [TODO.md](./TODO.md).
