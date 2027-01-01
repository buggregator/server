#!/bin/bash
# five rounds, one container at a time, the order swapped every round
cd "$(dirname "$0")"
for r in 1 2 3 4 5; do
  [ $((r%2)) = 1 ] && o="npx ours" || o="ours npx"
  for s in $o; do echo "round $r $s"; timeout 400 ./bench.sh $s $r > /dev/null 2>"results/err-$s-$r.log"; done
  echo "$r/5 rounds"
done
