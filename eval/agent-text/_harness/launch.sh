#!/bin/sh
S=/tmp/claude-0/s/685888657647/scratchpad/eval
cut -f1-3 $S/MAPPING.tsv | xargs -P 6 -L 1 sh -c '$0/run_one.sh "$1" "$2" "$3"' $S
echo ALL DONE
