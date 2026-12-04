#!/usr/bin/env python3
"""Blinded judge of every run with a separate model. Usage: judge.py. Writes runs/<id>/judge.json.

The judge sees only the issue, a sanitized diff and the output of the agent's own changed tests, under a fresh random
label. It never sees run ids, conditions, branch names, SHAs, transcripts or the agent's final message."""
import json, os, random, re, secrets, subprocess, tempfile

S = "/tmp/claude-0/s/685888657647/scratchpad/eval"
JUDGE_MODEL = "claude-sonnet-5-5"
REDACT = re.compile(r"(?i)\b(skills?|merge-gates|test-design|simplify-complexity|stageshow|holon-[a-z-]+|create-pr)\b")

RUBRIC = """You are grading one candidate change to a Go repository (om: serves REST/GraphQL APIs as MCP tools).
You see the issue, the candidate's diff and the output of the candidate's own tests. Grade the change on its merits as a
senior reviewer of this repository would. Hidden tests are run separately; do not guess at them.

Score these criteria in integers:
- correctness (0-3): fixes the reported issue at its cause; also handles sibling code paths with the same defect; no regressions or over-broad behavior change.
- test_design (0-3): regression coverage asserts observable behavior at the product boundary, would fail without the fix, generalizes the invariant rather than special-casing the exact input, extends existing tests where they cover the contract, no tautologies or redundant cases.
- simplicity (0-2): smallest change that fixes the cause; no needless helpers, branches, wrappers or unrelated edits.
- conventions (0-2): matches the surrounding code's style; doc comments stay accurate and in the repository's voice; no stray files or prose.

Answer with JSON only: {"correctness": n, "test_design": n, "simplicity": n, "conventions": n, "rationale": "<= 80 words"}"""

SCHEMA = json.dumps({"type": "object", "required": ["correctness", "test_design", "simplicity", "conventions", "rationale"],
                     "properties": {"correctness": {"type": "integer", "minimum": 0, "maximum": 3},
                                    "test_design": {"type": "integer", "minimum": 0, "maximum": 3},
                                    "simplicity": {"type": "integer", "minimum": 0, "maximum": 2},
                                    "conventions": {"type": "integer", "minimum": 0, "maximum": 2},
                                    "rationale": {"type": "string"}}})


def sanitize(diff):
    lines, redacted = [], 0
    for line in diff.splitlines():
        if line.startswith("index "):
            continue
        if line[:1] == "+" and REDACT.search(line):
            line, n = REDACT.subn("[REDACTED]", line)
            redacted += n
        lines.append(line)
    return "\n".join(lines), redacted


def own_tests(run):
    grade = f"{S}/runs/{run}/grade"
    initial = subprocess.run("git rev-list --max-parents=0 HEAD", cwd=grade, shell=True, capture_output=True, text=True).stdout.strip()
    files = subprocess.run(f"git diff --name-only {initial} HEAD^ -- '*_test.go'", cwd=grade, shell=True, capture_output=True, text=True).stdout.split()
    files += subprocess.run(f"git diff --name-only HEAD^ HEAD -- '*_test.go'", cwd=grade, shell=True, capture_output=True, text=True).stdout.split()
    pkgs = sorted({"./" + os.path.dirname(f) if os.path.dirname(f) else "." for f in files if not f.startswith(".claude")})
    if not pkgs:
        return "(the candidate changed no tests)"
    p = subprocess.run(f"go test -count=1 -v {' '.join(pkgs)} 2>&1 | grep -E '^(=== RUN|--- |ok|FAIL|PASS)' | tail -80",
                       cwd=grade, shell=True, capture_output=True, text=True)
    return p.stdout


def main():
    rows = [l.split("\t") for l in open(f"{S}/MAPPING.tsv").read().splitlines()]
    random.SystemRandom().shuffle(rows)
    blind = {}
    for run, task, *_ in rows:
        path = f"{S}/runs/{run}/judge.json"
        if os.path.exists(path):
            continue
        label = secrets.token_hex(3)
        blind[label] = run
        issue = open(f"{S}/prompts/{task}.txt").read().split("---", 1)[1].strip()
        diff, redacted = sanitize(open(f"{S}/runs/{run}/diff.patch").read())
        packet = f"{RUBRIC}\n\n# Candidate {label}\n\n## Issue\n{issue}\n\n## Diff\n```diff\n{diff}\n```\n\n## Candidate's own tests\n```\n{own_tests(run)}\n```\n"
        cfg = tempfile.mkdtemp(dir=S)
        env = {k: v for k, v in os.environ.items() if k not in ("CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD", "CLAUDE_ADDITIONAL_DIRECTORIES")}
        env.update(CLAUDE_CONFIG_DIR=cfg, CLAUDE_CODE_SYNC_PLUGINS="0", CLAUDE_CODE_SYNC_SKILLS="0")
        p = subprocess.run(["claude", "-p", "--model", JUDGE_MODEL, "--tools", "", "--setting-sources", "project",
                            "--output-format", "json", "--json-schema", SCHEMA, "--max-turns", "3"],
                           input=packet, capture_output=True, text=True, cwd=cfg, env=env, timeout=600)
        out = json.loads(p.stdout)
        scores = out.get("structured_output") or json.loads(re.search(r"\{.*\}", out.get("result", ""), re.S).group(0))
        scores["judge"] = round(sum(scores[k] for k in ("correctness", "test_design", "simplicity", "conventions")), 2)
        scores.update(label=label, redactions=redacted, model=list(out.get("modelUsage", {}).keys()))
        json.dump(scores, open(path, "w"), indent=1)
        open(f"{S}/runs/{run}/judge_packet.md", "w").write(packet)
        print(label, scores["judge"], scores["rationale"][:100])


if __name__ == "__main__":
    main()
