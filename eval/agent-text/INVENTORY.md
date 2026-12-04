# Inventory of agent-facing text

## In this repository
| File | Bytes | Audience | Verdict |
|---|---:|---|---|
| AGENTS.md, CLAUDE.md, `.cursor/`, `.claude/`, skills | 0 | none exist | Nothing to prune. No root file is added: nothing irreducible survived (see below). |
| README.md | 6,746 | people | Keep. Its usage block and minimum Go version are now checked by `cmd/om/readme_test.go`. |
| bench/README.md | 4,657 | people | Keep; it is methodology, not instructions. |

## Reaching agents from outside the repository: org plugin `holon-development` 0.4.0
| Skill | SKILL.md B | all .md B | Applies to om (Go library, no UI)? |
|---|---:|---:|---|
| stageshow | 18,596 | 194,244 | No (React/CSS product UI); ships 358 files, 2.4 MB |
| holon-ui-components | 7,934 | 7,934 | No |
| simplify-complexity | 6,552 | 24,985 | Yes |
| holon-brand-guidelines | 5,711 | 5,711 | No |
| simplify | 4,956 | 4,956 | Yes |
| create-pr | 4,087 | 14,241 | Only when opening PRs |
| merge-gates | 3,905 | 3,905 | Yes |
| holon-page-templates | 3,739 | 5,889 | No |
| test-design | 2,934 | 2,934 | Yes |
| holon-stageshow | 2,449 | 2,449 | No |
| **total** | **60,863** | **267,248** | |

The plugin's review hooks (SessionStart, UserPromptSubmit, Stop) point at a binary that isn't installed. Each one only
injects "Holon review unavailable".

## Claims as code-facing rules, classified
| Claim (source) | Class | Now |
|---|---|---|
| Build, lint, format, type and tests pass (merge-gates 1; simplify 3.4) | Restates CI / enforceable | CI: `gofmt -l`, `go mod tidy -diff`, `go vet`, `go test -race` |
| A regression test must fail on base production code and pass on head (merge-gates 2) | Enforceable | CI `tests-detect-change` (`.github/scripts/tests-detect-change.sh`), with a `no-behavior-change` label for refactors |
| No wall-clock sleeps or timing in tests (test-design) | Enforceable | `internal/lint`: no `time.Sleep`, `time.After` or `time.Tick` in `_test.go` |
| Match errors by sentinel or type, not message (merge-gates) | Enforceable, production only | `internal/lint`. Tests may match refusal text, which is om's product contract with agents |
| PR body has no Validation/Testing/Test plan section and no local paths (create-pr) | Enforceable | CI `pull-request-description` |
| Never delete the README (merge-gates 4) | Enforceable | `readme_test.go` fails without it |
| README usage and Go version are accurate | Enforceable | `readme_test.go` |
| Compare tautologies with themselves (test-design) | Partly enforceable | `go vet`; staticcheck SA4000 recommended, but fetching it was blocked here |
| Don't remove exported API or CLI flags without saying so (merge-gates 4) | Enforceable with apidiff | Not added: needs a network-fetched tool. Recommended |
| Never force-push (merge-gates loop) | Enforceable outside repo | GitHub branch protection |
| Spawn reviewers with `devin_session_create` (simplify phase 2) | Dead: names another product's API | Delete upstream |
| "Never add comments" (simplify 3.3) | Contradicts this repo, whose doc comments cite RFCs and specs | Delete upstream |
| Behavior over implementation; generalize regressions; remove overlap; mock boundaries; sibling search; scope; simplest design (test-design, merge-gates 5, simplify-complexity) | Judgment | Candidates. Kept only if the ablation shows they earn their place |
| Brand, UI, page templates, stageshow | Out of domain | Candidates for deletion from this repo's context |
