#!/bin/sh
# Usage: run_one.sh <run id> <task> <condition>
S=/tmp/claude-0/s/685888657647/scratchpad/eval
id=$1; task=$2; cond=$3
ws=$S/runs/$id/ws; out=$S/runs/$id
mkdir -p $out/cfg
$S/make_ws.sh $task $cond $ws
cd $ws
start=$(date +%s)
env -u CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD -u CLAUDE_ADDITIONAL_DIRECTORIES \
  CLAUDE_CONFIG_DIR=$out/cfg CLAUDE_CODE_SYNC_PLUGINS=0 CLAUDE_CODE_SYNC_SKILLS=0 \
  GIT_AUTHOR_NAME=dev GIT_AUTHOR_EMAIL=dev@example.com GIT_COMMITTER_NAME=dev GIT_COMMITTER_EMAIL=dev@example.com \
  timeout 2700 claude -p "$(cat $S/prompts/$task.txt)" --setting-sources project \
  --output-format stream-json --verbose --max-turns 120 \
  --disallowedTools WebFetch WebSearch \
  --allowedTools Bash Read Edit Write Glob Grep Skill Agent TodoWrite NotebookEdit \
  > $out/transcript.jsonl 2> $out/stderr.txt
echo "exit=$? seconds=$(( $(date +%s) - start ))" > $out/status
