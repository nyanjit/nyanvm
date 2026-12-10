#!/bin/sh
# Run every probe through nyancc. Usage: [MODE=kernel|baseline] ./run.sh [path-to-nyancc]
# MODE=kernel (default): the target kernel-like flags (-std=gnu11, -fgnuc-version, ...).
# MODE=baseline: today's dialect (-std=gnu23), to see each feature's status on its own.
# For the section/weak/alias probes it also emits an object and greps readelf.
NYANCC=$(realpath "${1:-$(dirname "$0")/../../../nyancc/nyancc}")
cd "$(dirname "$0")"
if [ "${MODE:-kernel}" = baseline ]; then
	FLAGS="-std=gnu23 -ffreestanding"
else
	FLAGS="-std=gnu11 -fgnuc-version=8.1 -Wno-pointer-sign -fno-strict-aliasing -fwrapv -fno-common -fno-delete-null-pointer-checks -fno-PIE -ffreestanding -nostdinc"
fi
OUT=$(mktemp -d)
pass=0; fail=0
for f in [0-9]*.c; do
	if "$NYANCC" $FLAGS -fsyntax-only "$f" >"$OUT/$f.log" 2>&1; then
		echo "PASS $f"; pass=$((pass+1))
	else
		echo "FAIL $f: $(head -1 "$OUT/$f.log")"; fail=$((fail+1))
	fi
done
for f in 03a_attr_section.c 03c_attr_weak_alias.c; do
	if "$NYANCC" $FLAGS -c "$f" -o "$OUT/$f.o" >/dev/null 2>&1; then
		echo "OBJ  $f:"; readelf -sSW "$OUT/$f.o" | grep -E 'initcall|WEAK|alias_fn|real_fn' | sed 's/^/     /'
	fi
done
echo "pass=$pass fail=$fail (logs in $OUT)"
