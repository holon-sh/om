#!/bin/sh
# Usage: make_ws.sh <task> <condition> <dir>: a fresh single-commit repo of the task base with the condition's skills.
set -eu
S=/tmp/claude-0/s/685888657647/scratchpad/eval
task=$1; cond=$2; dir=$3
mkdir -p "$dir"
cp -r $S/tasks/$task/. "$dir/"
if [ "$cond" != C ]; then mkdir -p "$dir/.claude/skills" && cp -r $S/skills/$cond/. "$dir/.claude/skills/"; fi
cd "$dir"
git init -q -b main
git add -A
GIT_AUTHOR_DATE=2026-12-01T00:00:00Z GIT_COMMITTER_DATE=2026-12-01T00:00:00Z git -c user.name=dev -c user.email=dev@example.com commit -qm "Initial commit"
