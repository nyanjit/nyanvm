# Documents for both humans and coding agents

* [README.md](./README.md) ... what NyanVM is, building and running it (`-root`, `-image` and its flags), what guests get, performance figures with their method, debugging variables, and limits.
* [TODO.md](./TODO.md) ... the project's to-do list: open follow-ups, in dated sections. Check and update it when picking up or finishing work.

# Documents for coding agents

* [./.agents/docs/ARCHITECTURE.md](./.agents/docs/ARCHITECTURE.md) ... how NyanVM is built: the translator's tiers, the interpreter, the platform, memory and faults, the embedded Sentry, images; and the invariants each relies on.
* [./.agents/docs/JOURNAL.md](./.agents/docs/JOURNAL.md) ... findings, decisions, benchmark results, and review history. Append-only.
* [./.agents/docs/LTM/INDEX.md](./.agents/docs/LTM/INDEX.md) ... long-term memory index for durable project knowledge under `./.agents/docs/LTM/`.
* `./.agents/skills/` ... project skills (also reachable as `.claude/skills`):
  * `good-sleep` distills JOURNAL entries into LTM topic documents, and moves their open items to `TODO.md`;
  * `deep-sleep` merges overlapping LTM documents into syntheses;
  * `reconcile-journal-ltm` audits that the journal's durable content is really in LTM, then removes consolidated entries;
  * `distill-memories` promotes durable LTM knowledge into `README.md`, `.agents/docs/ARCHITECTURE.md` and `.agents/docs/QUALITY_GATE.md`;
  * `nyanvm-bench` is the benchmark procedure for this shared host (`ab.sh`: idle X925 cores, interleaved A/B);
  * `nyanvm-guest-bringup` gets a new program or image running: `TestScanELF`, the interpreter fallback, differential tests against the CPU.

# Rules and protocols

## Journal, memory and to-dos

* Append to `./.agents/docs/JOURNAL.md` when work produces a design decision (with the alternatives rejected), a bug class and which test layer did or did not catch it, before/after benchmark results, or review findings. New entries go at the end, under `## YYYY-MM-DD — <short title>`. Do not edit or delete existing sections; only `reconcile-journal-ltm` removes entries, and only ones already consolidated into LTM.
* Open follow-ups go to `TODO.md`, not to the journal.
* LTM documents are edited and refined over time. Consult `./.agents/docs/LTM/INDEX.md` before re-investigating a subsystem.

## Boundaries

* **gVisor stays stock.** NyanVM embeds the Sentry as a library and configures it; it does not patch it. Find other levers.
* **nyanjit is another project.** Never modify `../nyanjit` or run commands that write there (including git operations). Lift guest code through nyanjit's IR rather than bypassing it; report backend bugs, missing operations and inefficiencies to the nyanjit session (or its maintainers) with a reproducer, and adopt their fixes when they land. Read its files only when the user has asked for it.
* **LGPL tools stay outside.** raptormark's decode-oracle (`../raptormark/tools/decode-oracle`) is run externally as a developer tool; never import or link it into NyanVM.
* Guests see only the CPU features the translator implements (`vm/features.go`). Advertising more turns into SIGILL.

## Testing

* Every instruction added to either tier gets a differential pattern against the CPU (`bt/diff_arm64_test.go`, or `bt/diffseq_arm64_test.go` for state carried between instructions). Show that a test fails on a broken implementation before trusting it.
* Run `go test ./...` and `NYANVM_INTERP=0 go test ./bt ./e2e` before reporting a translator change as done.

## File management

* Write summary documents for your work under `./.agents/docs`, not under `/tmp`.
* Temporary files (scratch trees, extracted images, profiles, benchmark binaries, logs) go under `./.agents-workspace/tmp`, not under `/tmp` and not in the version-controlled tree.
* Never delete user files without permission. Only files you created in this session under `./.agents-workspace/tmp/` are safe to delete. Assume all pre-existing files belong to the user.
* Never run `git stash` in the main tree (other sessions and the user edit it); build a baseline from a `git worktree` instead. Commit finished, tested work as it lands, one change per commit, without waiting to be asked; never commit failing tests, scratch files or other people's uncommitted edits.

## Shared host

* Other projects' Docker containers and tmux sessions run on this machine. Start containers with `--rm` and a `nyanvm-` name prefix, pin them with `--cpuset-cpus`, and never stop, kill, remove or prune containers or images you did not start.
* Pin heavy jobs with `taskset` and bound them with `timeout`. Benchmarks run on the idlest Cortex-X925 cores (5-9, 15-19), alternating the binaries being compared; see `nyanvm-bench`.

## Style

* Repo-authored documentation uses half-width parentheses and colons, and no full-width punctuation.
* The product is **NyanVM** in prose; `nyanvm` is the command, the Go module and package paths, file names, skill names, environment variables (`NYANVM_*`) and the guest hostname.
* Match the surrounding code's style, comment density and naming; `gofmt` every Go file you change.
