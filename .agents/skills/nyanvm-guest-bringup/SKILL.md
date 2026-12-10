---
name: nyanvm-guest-bringup
description: "Get a new guest program or container image running on NyanVM: find the unsupported instructions at once with TestScanELF, implement them in the translator or the interpreter with differential tests against the CPU, and diagnose SIGILLs, translation failures and missing kernel features. Use when a guest dies with SIGILL, a translation error, or behaves differently from a native run."
user-invocable: true
allowed-tools: Bash, Read, Write, Edit, Grep, Glob
---

# Bringing up a guest

## 1. Run it and read the failure

```sh
NYANVM_DEBUG=1 nyanvm -image REF -- PROGRAM ARGS 2>&1 | grep -v 'fault #'
```

- `SIGILL at PC: ENCODING MNEMONIC` names an instruction neither tier handles.
- `translation at PC (INSN, N insns) failed: ...` is a translation the backend refused. The translator narrows it to the one instruction (which then goes to `Emulate`), so the guest keeps running; the cause is usually a nyanjit bug: reproduce it on the instruction words and report it to the nyanjit session.
- Wrong output with no error: compare with a native run, then bisect with `NYANVM_INTERP=0` (no interpreter) and the other knobs read in `bt/translate.go` (`NYANVM_REGIONS`, `NYANVM_COUNT`, `NYANVM_BATCH`, `NYANVM_STREAM`).

## 2. Find all missing instructions at once

Rather than one SIGILL per run, scan the executable sections of the program and every library it loads:

```sh
SCAN="path/to/bin path/to/lib1.so ..." go test -v -run TestScanELF ./bt
```

It lists unsupported encodings by mnemonic, most frequent first, with an example of each. Static counts include code the guest never runs: instructions behind CPU features the guest is not offered (`vm/features.go` masks AT_HWCAP to FP, ASIMD and atomics, so AES, SHA, PMULL and CRC32 paths stay unused) can be ignored. `NYANVM_INTERPLOG=FILE` records what the interpreter declined at run time; raptormark's decode-oracle can name those encodings (run it externally, it is LGPL).

## 3. Implement

- **Translator** (`bt/simd.go`, `bt/dp.go`, `bt/fp.go`, ...): for code that runs hot. Emit nyanjit IR through `irb`; if the IR lacks an operation (for example a dynamic byte shuffle for TBL), ask the nyanjit session rather than working around it.
- **Interpreter** (`bt/interp*.go`): `Emulate` falls back to the interpreter for register-only instructions the translator leaves out, so one implementation covers both tiers, slowly. Floating point there is only valid while the guest's FPCR is the default; decline otherwise.
- Go float arithmetic may swap the operands of commutative operations, which changes which NaN ARM returns: use `fpNaNs`/`fpArith`, not bare `a*b`.

## 4. Test against the CPU

Every new encoding gets a pattern in `bt/diff_arm64_test.go` (single instructions, both tiers, random states including NaNs and edge values) or, for state carried between instructions, a sequence in `bt/diffseq_arm64_test.go`. Show the test fails with a deliberately broken implementation before trusting it. `go test ./bt ./e2e` and `NYANVM_INTERP=0 go test ./bt ./e2e` must both pass.

## 5. Kernel-side features

Missing guest features are often setup, not instructions: networking (`vm/net.go`), the console and controlling terminal (`vm/vm.go`), `/etc/hosts` defaults, credentials (`vm/user.go`). gVisor stays stock: configure it, never patch it.
