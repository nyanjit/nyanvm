#!/bin/bash
# ab.sh ROUNDS BIN_A BIN_B -- ARGS: pins to the currently idlest X925 cores
# and interleaves A and B, printing each one's sorted results of ARGS.
S=${AB_OUT:-$(git rev-parse --show-toplevel)/.agents-workspace/tmp}; mkdir -p $S; rounds=$1 a=$2 b=$3; shift 4
x=$(grep -E "^cpu[0-9]+ " /proc/stat); sleep 1; y=$(grep -E "^cpu[0-9]+ " /proc/stat)
cores=$(paste <(echo "$x") <(echo "$y") | awk '{t1=0; for(i=2;i<=11;i++) t1+=$i; i1=$5+$6; t2=0; for(i=13;i<=22;i++) t2+=$i; i2=$16+$17; c=substr($1,4); if (c ~ /^(5|6|7|8|9|15|16|17|18|19)$/) printf "%d %s\n", 1000*(1-(i2-i1)/(t2-t1)), c}' | sort -n | head -2 | awk '{print $2}' | paste -sd,)
echo "cores $cores"
: > $S/ab-a.txt; : > $S/ab-b.txt
for r in $(seq 1 $rounds); do
  taskset -c $cores $a "$@" >> $S/ab-a.txt 2>/dev/null
  taskset -c $cores $b "$@" >> $S/ab-b.txt 2>/dev/null
done
for f in a b; do echo "$f: $(awk '{t[$1]=t[$1]" "$2} END{for(k in t){n=split(t[k],v," "); asort(v); printf "%s median %s [%s..%s]  ", k, v[int((n+1)/2)], v[1], v[n]}}' $S/ab-$f.txt)"; done
