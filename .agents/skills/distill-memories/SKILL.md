---
name: distill-memories
description: Read `.agents/docs/JOURNAL.md` and `.agents/docs/LTM/` documents, find durable knowledge that belongs in the canonical docs, and update those documents with concise synthesized findings. Targets are `README.md`, `.agents/docs/ARCHITECTURE.md` and `.agents/docs/QUALITY_GATE.md`. Use when journal or LTM notes have accumulated user-facing, design or convention knowledge that should be promoted into the project's canonical documentation.
user-invocable: true
allowed-tools: Bash, Read, Write, Edit, Grep, Glob
---

# Distill Memories

## Overview

Promote durable facts from `.agents/docs/JOURNAL.md` and `.agents/docs/LTM/` into the project's canonical documentation, keeping these up to date:

a. `README.md` ... the human-facing description of NyanVM: what it is, the `nyanvm` command line (`-root`, `-image` and its reference forms, `-e`, `-u`, `-w`, `-entrypoint`, `-cache`), what guests and images are known to run, limits, and performance figures with how they were measured. Create it on the first promotion if it does not exist yet.
b. `.agents/docs/ARCHITECTURE.md` ... the implementation guide: the translator's tiers and regions, the interpreter and `Emulate`, the platform's dispatch loop, memory and faults, the embedded Sentry and its setup, image handling, and the invariants each relies on.
c. `.agents/docs/QUALITY_GATE.md` ... the checklist a change must pass before it is reported as done, and the implementation conventions. Create it on the first promotion if it does not exist yet.

## Sources: JOURNAL and LTM

- `.agents/docs/JOURNAL.md` is the append-only log of findings, decisions, benchmark results and review history. It holds the **freshest** durable facts, including changes not yet consolidated into LTM.
- `.agents/docs/LTM/` holds the consolidated, topic-organized reference material (`INDEX.md` is its table of contents).

Read both. When JOURNAL and LTM overlap, treat LTM as the settled synthesis and JOURNAL as the source of anything newer than the last consolidation.

## Read in This Order

1. `README.md` (if it exists), `.agents/docs/ARCHITECTURE.md` and `.agents/docs/QUALITY_GATE.md` (if it exists).
2. `.agents/docs/JOURNAL.md` (at least the entries since the last consolidation record) and `.agents/docs/LTM/INDEX.md`.
3. Only the LTM documents relevant to the gaps you found.

The source of truth for any contract is the code. Verify a fact against it (flags and their defaults, environment knobs such as `NYANVM_INTERP`, constants such as `HotThreshold`, test names) before writing it into `README.md` or `ARCHITECTURE.md`.

## Classify Findings Before Editing

- `README.md`: what a user observes. Command-line behaviour, supported image sources, what runs, limits, performance figures and their method.
- `.agents/docs/ARCHITECTURE.md`: implementation rationale and invariants, for example why a translation records the code its flag liveness read, or why the region budget is counted at loop headers.
- `.agents/docs/QUALITY_GATE.md`: a check or convention for every future change (for example: new instructions get a differential pattern; benchmark A/B runs are pinned and interleaved).
- None of them: narrow bug history, one-off investigations, temporary workarounds.

Prefer durable knowledge over incident history. Convert timelines into timeless guidance.

## Update Strategy

- Synthesize; do not copy JOURNAL/LTM prose verbatim.
- Merge into existing sections when possible; add a section only for a stable topic the document lacks.
- Keep summaries compact and preserve exact file paths, identifiers and figures.
- Performance figures in `README.md` come from one measurement run with its method stated (see the `nyanvm-bench` skill); do not mix cells from different runs.
- If sources disagree with each other or with the code, call it out or ask the user before cementing one interpretation.

## Validation

1. Re-read the edited sections of every document you changed.
2. Check that each added fact is supported by a source note and verified against the code.
3. Keep the documentation style rules in `AGENTS.md`: half-width parentheses and colons, no full-width punctuation.
