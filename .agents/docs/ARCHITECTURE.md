# NyanVM architecture

NyanVM runs unmodified arm64 Linux programs and OCI container images inside one Go process. The gVisor Sentry, embedded as a library and kept stock, is the kernel. Guest code is translated arm64 to arm64 through nyanjit's IR rather than run natively: native execution would share the host address space (no fork) and guests would clobber registers Go's runtime relies on.

## Packages

| Package | Role |
|---------|------|
| `cmd/nyanvm` | The command line: `-root DIR` or `-image REF`, docker-run-like overrides (`-e`, `-u`, `-w`, `-entrypoint`), `-cache` (default `$XDG_CACHE_HOME/nyanvm`) |
| `vm` | Boots the Sentry (`vm.Boot`) and runs a process (`VM.Run`): root filesystem, `/proc` `/sys` `/dev` `/dev/pts`, stdio and console, credentials, networking, guest CPU features |
| `image` | Opens OCI images (registry, `oci:DIR`, `oci-archive:`, `docker-archive:`) with go-containerregistry and flattens their layers |
| `platform/nyanjit` | The gVisor platform: address spaces, contexts, the dispatch loop between the interpreter and translated code, interrupts, signals |
| `bt` | The translator (blocks, regions, flags, raw IR emission), the interpreter, `Emulate`, the translation caches |
| `mm` | `mm.Space`: a guest address window in the host address space, with a permission table |
| `hwfault` | SIGSEGV/SIGBUS handling for translated code: fault tables map a faulting host PC back to guest state |

## Execution tiers

1. **Interpreter** (`bt/interp*.go`): code runs interpreted for its first `InterpretLimit` (512, `NYANVM_INTERP`) entries, counted per address in a hashed table (`Translator.Cold`). One call runs up to `maxInterpretBlocks` (256) blocks, continuing across cold blocks. Most shell-style code never leaves this tier.
2. **First-tier blocks**: a block (up to `MaxBlockInsns`, 128) compiled by nyanjit's baseline engine. Blocks count their own entries in a word of their own, chain through the jump table like settled code, and return once at their entry when the count reaches `HotThreshold` (4096, `NYANVM_HOT`).
3. **Regions and chained blocks**: at the threshold the dispatch loop promotes the block: a region (up to 16 blocks, loops inside) or a chained block. Regions keep guest registers in nyanjit Vars, take branches between their blocks directly, and leave through exits that write back what changed.

`Emulate` handles what the tiers leave out: MRS of ID/counter registers, cache maintenance, FRINT/FCVT rounding modes, then any register-only instruction the interpreter implements. A translation the backend refuses is narrowed by halving the block down to the single instruction, which becomes an `ExitEmulate` exit, so a backend bug costs speed, not the guest.

## Invariants

- **Translations are shared across address spaces and validated by code bytes** (`Block.matches`): the guest ranges translated, and every word read by look-ahead outside them (`Block.deps`, from flag liveness), must match before reuse. Any new look-ahead must record what it reads.
- **Flags are lazy**: compares, logic ops and CCMP keep their operands (`flags` in `bt/block.go`); a condition becomes a predicate on them, and the NZCV word is built only when the flags leave the block and are not dead at every successor (`bt/flagslive.go` follows B and both ways of CBZ/CBNZ/TBZ/TBNZ).
- **Compare immediates** are used only when CMP can encode them (`cmpImmediate`).
- **Region budget**: regions take at most `regionBudget` (1<<14) back edges before returning to the dispatcher, so a guest loop cannot starve the Go scheduler, the GC or Sentry interrupts. Loop headers (targets of direct branches from blocks at or after them) count it inline; other back edges count it in a stub.
- **Chain budget**: chained execution returns to the dispatch loop after `chainBudget` (1<<12) chained entries; `Interrupt` zeroes it (and sets an atomic kick) to stop a running context.
- **Guest CPU features**: AT_HWCAP is masked to FP, ASIMD, atomics and the event stream (`vm/features.go`).
- **Interpreter floating point** uses Go float operations, valid only while the guest's FPCR is the default, and picks NaN operands explicitly (`fpNaNs`) because Go may swap commutative operands.

## Guest system

- **Root filesystem**: an in-memory tmpfs, populated from a host directory (`-root`) or from an image's flattened layers (`vm/tar.go`: modes including setuid, owners, times, hard and symbolic links; devices skipped). Empty or missing `/etc/hosts` and `/etc/hostname` are filled in.
- **Networking**: gVisor netstack with a loopback interface only (`vm/net.go`), plus netlink routing sockets.
- **Console**: a terminal on stdin is imported as the console and becomes the controlling terminal of the guest's session.
- **Credentials**: an image's `User` is looked up in the guest's `/etc/passwd` and `/etc/group`, the primary group included among the supplementary groups as Docker does; `HOME` comes from passwd; bare program names are resolved in the guest's `PATH`.

## Tests

| Layer | Where | What |
|-------|-------|------|
| Differential | `bt/diff_arm64_test.go`, `bt/diffseq_arm64_test.go` | Random encodings and states, run natively and on both tiers |
| Code quality | `bt/quality_test.go` (`TestCodeQuality`) | Host instructions per guest instruction of the regions of a benchmark program |
| Coverage scan | `bt/scan_test.go` (`TestScanELF`, `SCAN=...`) | Unsupported encodings in ELF files |
| End to end | `e2e/` | Guest programs (nolibc, glibc static, busybox) and an OCI image, compared with native runs or expected output |
