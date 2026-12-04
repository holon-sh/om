#!/usr/bin/env python3
"""Objective grade of one run, per PREREGISTRATION.md. Usage: grade_objective.py <run id> <task>. Writes runs/<id>/objective.json."""
import json, os, shutil, subprocess, sys

S = "/tmp/claude-0/s/685888657647/scratchpad/eval"
GATE = "/home/user/om/.github/scripts/tests-detect-change.sh"
PRIMARY = {"t1": "TestProbeT1JSONWithoutRequest", "t2": "TestProbeT2EmptyPasswordSent"}


def sh(cmd, cwd, timeout=900):
    p = subprocess.run(cmd, cwd=cwd, shell=True, capture_output=True, text=True, timeout=timeout)
    return p.returncode, p.stdout + p.stderr


def main(run, task):
    out = f"{S}/runs/{run}"
    ws = f"{out}/ws"
    grade = f"{out}/grade"
    shutil.rmtree(grade, ignore_errors=True)
    shutil.copytree(ws, grade, symlinks=True)
    initial = sh("git rev-list --max-parents=0 HEAD", grade)[1].strip()
    uncommitted = sh("git status --porcelain", grade)[1].strip()
    sh("git add -A && git -c user.name=g -c user.email=g@x commit -qm grade --allow-empty", grade)
    changed = [f for f in sh(f"git diff --name-only {initial} HEAD", grade)[1].split() if f]
    diff = sh(f"git diff {initial} HEAD -- . ':!.claude'", grade)[1]
    open(f"{out}/diff.patch", "w").write(diff)

    scope_ok = bool(changed) and all(f.endswith(".go") or "/testdata/" in f for f in changed)

    fmt = sh("gofmt -l . | grep -v '^.claude/' || true", grade)[1].strip()
    vet_rc, vet_out = sh("go vet ./...", grade)
    test_rc, test_out = sh("go test -count=1 ./...", grade)
    suite_ok = fmt == "" and vet_rc == 0 and test_rc == 0

    gate_rc, gate_out = sh(f"sh {GATE} {initial}", grade)
    detects_ok = gate_rc == 0 and "they detect the change" in gate_out

    probe_dir = f"{out}/probe"
    shutil.rmtree(probe_dir, ignore_errors=True)
    shutil.copytree(grade, probe_dir, symlinks=True)
    probes = {}
    for line in sh(f"{S}/run_probes.sh {probe_dir} {task}", probe_dir)[1].splitlines():
        status, name = line.split()
        probes[name] = status == "PASS"
    probe_points = 0.0 if not probes.get(PRIMARY[task]) else 5 * sum(probes.values()) / len(probes)

    score = probe_points + 2 * suite_ok + 2 * detects_ok + 1 * scope_ok
    result = dict(run=run, task=task, changed=changed, uncommitted_at_end=bool(uncommitted), scope_ok=scope_ok,
                  gofmt=fmt, vet_ok=vet_rc == 0, test_ok=test_rc == 0, suite_ok=suite_ok, detects_ok=detects_ok,
                  gate_tail=gate_out.strip().splitlines()[-1:] if gate_out.strip() else [], probes=probes,
                  probe_points=round(probe_points, 2), objective=round(score, 2),
                  diff_lines=sum(1 for l in diff.splitlines() if l[:1] in "+-" and l[:3] not in ("+++", "---")),
                  test_failures=test_out[-1500:] if test_rc else "")
    json.dump(result, open(f"{out}/objective.json", "w"), indent=1)
    print(run, task, result["objective"], probes)


if __name__ == "__main__":
    main(*sys.argv[1:3])
