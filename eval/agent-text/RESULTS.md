# Results: does agent-facing text earn its context window in om?

Pre-registered in `PREREGISTRATION.md` (commit aae16c5, before any run). 18 replicates: 2 tasks × 3 conditions × 3.
Every run was valid: no reads of the real repo, no network fetches of om, no WebFetch or WebSearch, no errors.

## Scorecard (median of total = objective 0–10 + blinded judge 0–10)
| Condition | Text | Pooled | T1 | T2 | Judge | Mean cost | Turns | Seconds |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| A: all 10 skills | 60.9 KB SKILL.md | 19.0 | 19.0 | **17.0** | 9.0 | $0.49 | 24 | 93 |
| B: 4 code skills | 18.3 KB | 18.0 (18.5 flake-adjusted) | 19.0 | 18.0 | 8.5 | $0.44 | 21 | 79 |
| C: nothing | 0 B | **19.0** | 19.0 | **20.0** | 9.0 | **$0.36** | **17.5** | **67** |

The objective score was 10/10 in 17 of 18 runs: every probe passed, every regression test failed on the base, and
scope was clean. The exception (B, T2, replicate 3) lost 2 points to the pre-existing flake in `TestUpstreamConnections`.
That test failed 1 of 20 runs on the untouched base and 2 of 20 on that run, and the run never touched `cmd/om`.
Adjusting for the flake does not change any decision. Per-run data are in `runs.json`, `scorecard.txt` and `diffs/`.

## Decision under the pre-registered rule
- B vs C: −1.0 (flake-adjusted −0.5) → **drop B's extra text**.
- A vs B: +1.0 (+0.5) → **drop A's extra text**. A vs C: 0.0 → **drop**.

Applied: `.claude/settings.json` disables `holon-development@synced` for this repository. Verified: a session with
the user's normal settings no longer lists any of its skills. No root AGENTS.md or CLAUDE.md is added: nothing
irreducible survived the inventory.

## Never opened
- 9 of the 10 skills were never invoked in any of the 12 runs that had them. That includes test-design, merge-gates and
  simplify-complexity, the three written for exactly these tasks.
- `simplify` was invoked in 12 of 12 A and B runs, apparently prompted by "get the change ready to merge". It tells the agent to fan
  out reviewers with `devin_session_create`, another product's API. Zero subagents were spawned.
- No run read any skill reference file: the golden refactors, golden tests, PR examples or golden sets (230 KB of .md).
  The links from `simplify` to test-design and simplify-complexity were never followed.

## Where text hurt or helped
- **Hurt, T2:** the median fell from 20 (C) to 17 (A). Both test-design and merge-gates say to extend the existing test of a
  contract. Yet the existing `TestSecuritySchemes` table was extended in 3/3 C runs, 2/3 B runs and only 1/3 A runs.
  The others added standalone tests, and the judge docked them for it and for wordier doc comments.
- **Cost:** skills added 36% to the mean cost, 37% to the median turns and 39% to the wall time (A vs C), with no gain.
- **Helped:** nowhere measurable. T1 tied at 19 in all three conditions.

## Failure modes turned into code, not prose
- The flaky `TestUpstreamConnections` bound (64) was below real bursts of up to 114 connections. Measured: the fixed code opens
  30–114 (31–40 under -race), and the regression it guards (#59) opens 260–383. The bound is now a quarter of the calls
  (160), and the test still fails the regression.
- The skill rules that can be checked mechanically are now checks (`INVENTORY.md`): the lint test, the README test, CI gofmt and
  tidy, the tests-detect-change gate and the PR description check.

## Limits
n = 3 per cell and the tasks hit an objective ceiling, so a benefit on harder tasks can't be excluded. But the rule
puts the burden on the text, and none of it met that burden. The skills were installed as project skills, not under
the plugin's namespace. There was one judge sample per run. The harness in `_harness/` uses this session's scratchpad paths.
For the plugin owners: delete the Devin instructions and "Never add comments" from `simplify`, which contradicts
repositories whose doc comments cite specs. Scope the UI, brand and stageshow skills to UI repositories.
