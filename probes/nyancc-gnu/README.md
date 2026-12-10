# nyancc GNU C probes for LKL

These are repro files for the request to nyancc for the GNU C needed by Linux/LKL. File names carry the request item number (01 = P0-1, ... 09 = P1-9). Each file is a minimal case taken from the idiom the kernel uses.

    MODE=baseline ./run.sh   # today's dialect (-std=gnu23): per-feature status
    ./run.sh                 # target kernel flags (-std=gnu11 -fgnuc-version=8.1 -Wno-pointer-sign ...)
    ./run.sh /path/to/nyancc # a different binary (default ../../../nyancc/nyancc)

A probe passes when `-fsyntax-only` succeeds. `03a` and `03c` are also emitted with `-c`, and `readelf` must show the `.initcall6.init` section and the WEAK and alias symbols. The `_Static_assert`s in `03b`, `03d` and `05a` check the gcc layouts.

Baseline on 2026-12-10 (nyancc binary of Dec 10 00:52): 1 of 21 passes (`02b_counter.c`: `__COUNTER__` already works). In kernel mode all 21 stop at `-std=gnu11`.
