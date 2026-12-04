#!/bin/sh
# Usage: run_probes.sh <tree> <task>; prints one PASS/FAIL line per probe, each probe run on its own.
S=/tmp/claude-0/s/685888657647/scratchpad/eval
tree=$1; task=$2
cp -r $S/probes/$task/. $tree/
cd $tree
for spec in $(cat $S/probes/$task.list); do
  pkg=${spec%%:*}; name=${spec#*:}
  if go test -count=1 -run "^$name\$" $pkg >/dev/null 2>&1; then echo "PASS $name"; else echo "FAIL $name"; fi
done
