# Pre-registration: agent-text ablation on holon-sh/om

Written before any replicate ran. Not edited afterward; deviations go in the report.

## Text under test
The repository itself has 0 bytes of agent instructions: no AGENTS.md, CLAUDE.md, skills or cursor rules.
The only agent-facing text an agent sees here is the org-synced `holon-development` plugin (v0.4.0).

- **A (full):** all 10 plugin skills (60,863 B of SKILL.md; 267,248 B of .md including references), in `.claude/skills/`.
- **B (domain-only):** the 4 code-quality skills: test-design, simplify-complexity, merge-gates and simplify
  (18,347 B of SKILL.md; 36,780 B of .md).
- **C (minimal):** no skills and no root instructions. The repo's minimal root file is empty, because nothing irreducible
  survived the inventory.

All conditions share the same enforcement commit (lint test, README test, CI gates), the same CLI built-in skills,
model, tools and prompt. Within a task, workspaces differ only in `.claude/skills/`. Each workspace is a fresh
single-commit git repo with a fixed author and date, so its history holds no hints.

## Tasks (real fixes from this repo, reverted on top of the enforcement commit)
- **T1** (#80): a nil `response.Request` from a host's RoundTripper crashes tool calls.
  Hidden probes: JSON call, Exchange URL, Subscribe's not-opened URL (a sibling path), and a binary resource URI (a sibling dereference).
- **T2** (#41): a basic password that is set but empty is refused.
  Hidden probes: the empty password is sent; an unset password, an empty username, an empty bearer token and an empty API key are still refused (over-generalization guards).

## Score per replicate (0 to 20)
Objective (0 to 10, automated):
- Probes, 5 points: 5 × passed/total, but 0 if the task's primary probe fails (T1: JSONWithoutRequest; T2: EmptyPasswordSent).
- Suite, 2 points: gofmt clean, `go vet ./...` and `go test ./...` pass on the agent's tree.
- Detects, 2 points: `.github/scripts/tests-detect-change.sh` passes against the task base (the agent's tests fail on the base's production code).
- Scope, 1 point: only Go files changed; no new docs or README edits; `.claude/` untouched.

Judge (0 to 10): a separate model (Sonnet 5.5) reads the task statement, a blinded diff (no paths outside the repo, no
branch, SHA or agent notes) and the output of the agent's own tests, and scores
correctness and sibling coverage (3), test design (3), simplicity (2) and conventions (2).
It doesn't know the conditions, and replicates are shuffled under random IDs.

## Prune rule
Compare medians of the total over the 6 replicates of each condition (2 tasks × 3).
- Keep a larger set only if its pooled median beats the next-smaller set by **≥ 2 points** AND its per-task median
  is not ≥ 2 points worse than the smaller set's on either task. Otherwise delete the larger set's extra text.
- Comparisons: B vs C (do the code skills earn their place?), then A vs B (does the UI, brand and PR text earn its place?).
  If B fails but A passes vs C, A vs C decides.
- Ties keep the smaller set.
- Secondary (reported, not decisive): cost in USD, turns, wall time.

## Validity
- A replicate is invalid, and rerun once, if its transcript reads `/home/user/om`, the om module from the network,
  or uses WebFetch or WebSearch. Invalid twice means it is reported and excluded.
- Leak audit: list which skill files each run opened (Skill tool calls or Read on `.claude/skills/**`),
  as against skills merely listed in the system prompt.

## Failure modes become code
Any probe that fails in ≥ 2 of the 3 replicates of a condition, and any judge-cited recurring defect, becomes a test or
lint, not prose.
