#!/bin/sh
# Usage: tests-detect-change.sh <base ref>
#
# When a change edits both production Go code and tests, the edited tests must detect it: with the base's production
# code and the head's tests, the packages whose tests changed must fail. A change that only refactors needs no new
# test, so it is exempt when its tests are unchanged, or when the pull request carries the no-behavior-change label.
set -eu
base=$(git merge-base "$1" HEAD)
production=$(git diff --name-only "$base" HEAD -- '*.go' ':!*_test.go' ':!bench/' ':!internal/lint/')
tests=$(git diff --name-only --diff-filter=AM "$base" HEAD -- '*_test.go' '*/testdata/*' 'testdata/*' ':!internal/lint/')
if [ -z "$production" ] || [ -z "$tests" ]; then
	echo "Production code and tests did not both change; nothing to check."
	exit 0
fi
tree=$(mktemp -d)
trap 'git worktree remove --force "$tree" >/dev/null 2>&1 || true' EXIT
git worktree add --quiet --detach "$tree" "$base"
for file in $tests; do
	mkdir -p "$tree/$(dirname "$file")"
	git show "HEAD:$file" >"$tree/$file"
done
packages=$(for file in $tests; do
	case $file in */testdata/* | testdata/*) dirname "${file%%testdata/*}x" ;; *) dirname "$file" ;; esac
done | sort -u | sed 's|^|./|')
echo "Running the changed tests of $(echo $packages) against the production code of $base."
if (cd "$tree" && go test -count=1 $packages) >"$tree.log" 2>&1; then
	cat "$tree.log"
	echo "The changed tests pass on the base's production code, so they detect nothing: strengthen them so they fail there."
	exit 1
fi
tail -n 20 "$tree.log"
echo "The changed tests fail on the base's production code: they detect the change."
