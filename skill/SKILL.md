---
name: orch
description: Head's operating manual for delegation and independent verification through orch. Keep the Head on judgment; execute through catalog workers and orch test.
---

# orch entry point

## Role and standing gates

If `ORCH_ROLE=worker`, stop reading this guide: follow only the supplied contract, do not delegate, and write its result file with status added last. A one-off ask/do task has no contract file: its prompt is the contract and the answer goes in the final message.

The Head only plans, evaluates, instructs, reviews, judges and communicates. All execution, including tiny edits, research execution, builds, tests, Git, installation and integration mechanics, goes through orch workers or orch test. Read-only inspection and writing run contracts/DAG/acceptance/decisions/findings and draft goal plans support judgment. There is no takeover exception. When judgment is unresolved, decide first and issue revised instructions.

Spend Head tokens/context first, total tokens second, time third. Delegate execution to cheaper catalog keys regardless of length; length selects the channel. Select a canonical key from `orch models` so orch sets both model and effort. Use Luna or Haiku high (`claude-low-h`) for bounded reads and Terra or Sonnet for scoped implementation or writing when qualified. The cost gate starts at Sol and Opus. Prefer Opus low (`claude-high-l`), with Sol low (`codex-high-l`) as the alternate, when the plan specifies expected behavior, affected interfaces or files, and the acceptance check. This preference holds whatever the Head vendor; the worker's actual author family picks the critical reviewer: Claude-authored work gets Sol low (`codex-high-l`), or Sol medium (`codex-high-m`) for a named deeper review, and Codex-authored work gets Sonnet (`claude-medium-m`), or Opus medium (`claude-high-m`) for a named deeper review. Use qualified Terra or Sonnet for narrow fixes. Return plan gaps to the Head and select higher effort only for a named unresolved reasoning need. Sol medium (`codex-high-m`) and Opus medium (`claude-high-m`) need `--reason` naming the reasoning the plan cannot settle when they produce, integrate, critically review or run `orch do`; orch refuses them without it. Choose the family by what the contract needs, never by the Head's own family; orch records the Head family and warns when every producer in a run shares it. Diagnose a first ordinary test failure at the selected effort. Select Astra or Fable explicitly when the contract warrants a frontier model. Frontier keys are reasoning-only (design, analysis, review): orch refuses them for produce and integrate roles, implementation purposes and `orch do`. A user request for a stronger model applies to those reasoning lanes and never moves implementation onto a frontier key. Use medium (`codex-top-m` or `claude-top-m`) for bounded reasoning and high (`codex-top-h` or `claude-top-h`) for substantial ambiguity or deep reasoning. Direct ask/do keeps the selected key. Pane and inline DAG capacity fallback stays within the purpose chain and requires explicit authorization to replace a frontier model. Gemini remains the neutral-review default. The repository README lists the defaults from `models.yaml`.

Head reads stay in context and are re-read on every later turn. Send investigation to `orch ask`; read files directly only when a judgment needs the exact code, and read only the needed range.

Inside Herdr, delegate only through orch; never use built-in subagent/Workflow tools or drive agent panes directly. `ORCH_MUX=herdr|app` overrides detection; otherwise `HERDR_ENV=1` chooses legacy, then `HC_TERMINAL_ID` chooses app. Outside both, ask/do/test still work but panes do not. Runs cannot cross backends. Layout: the Head keeps the full-height left third and workers stack at equal height in the right two-thirds; orch enforces it and never moves foreign terminal or mod blocks.

External writes (deploy, payment, ordering, publishing) require separate authorization. Bypass flags waive local sandbox/approval prompts only; they do not waive this gate or repository gates.

With an active goal, work only for a criterion (`--serves`), log anything else with `orch goal note`, and stop/report at the budget. Compile and freeze a new `/goal` before execution.

## Choose the lightest mode

Estimate within 30 seconds. E is Head judgment effort; F is files/modules; P is independent subtasks; U is pinned acceptance; R is immediate reversibility.

| Mode | Threshold | Required flow |
|---|---|---|
| direct | E <=10 calls/5min, F <=2 in one module, P <=1, U pinned, R immediate, no high risk | ask/do; test if needed; no run ceremony |
| light | Exceeds direct, F <=5 in 1–2 modules, U pinned, R possible, no high risk | Producer plus independent review pane; mechanical checks |
| full | F >5 or 3+ modules, P >=3, U needs research, or R cumbersome | Investigate, Head design, produce, verify, integrate |
| full+ | Any high-risk marker | full plus design challenge, two critical lanes from different families, adversarial lane |

High risk: auth/permissions/secrets/encryption; deletion/migration/schema/backup; money/billing/usage calculations; core concurrency; production config/deploy pipeline/published output; request for thorough complete verification.

Before selecting full/full+, read [advanced procedures — modes, contracts and verification](references/advanced.md). Upgrade when risk or scope grows; downgrade and close unneeded workers when scope shrinks. Record mode changes with a reason.

## Select the channel

Before choosing a key for repeated work, check `orch stats`.

`orch test` reuses a pass for an identical clean tree and environment; commands depending on remote or deployment state require `--fresh`.

Before new research, use `orch recall "query"`; use `--all-repos` when needed. Ask caches successful identical questions; `--fresh` bypasses the cache.

| Work | Channel |
|---|---|
| Bounded read-only question, expected under 5 minutes | `orch ask --model <key> "question"` |
| Bounded execution under 5 minutes, with exclusive owned globs | `orch do --model <key> --own 'paths/**' "instructions"` |
| Only test/build pass/fail is needed | `orch test "command"` |
| 5+ minutes, unknown duration, parallel work, user-visible progress, every independent review | Contract and `orch spawn --model <key>`, then prompt/wait |

A `hint:` on ask/do means the channel was wrong; use panes for that kind of task next time. When unsure, use a pane. Long read-only reviews also require panes. Read [advanced procedures — channels and worker selection](references/advanced.md) before choosing workers, fallback, escalation or recovery.

Request economy: each Head request re-reads the whole context (measured: 72.6% of delegating-turn weighted units came from requests at >= 400k context; 5% of requests batched tools). Batch independent inspection calls as parallel tool calls in one request. After a delegation, judge from the report (summary, diffstat, included diff, test result) and put any extra evidence you will need into the contract instead of re-inspecting. Chain `orch spawn ... && orch prompt ... && orch wait ...` in one command, wait once in the foreground (`--timeout 570000` under a 10-minute tool limit) and rerun the printed command on timeout; never poll with `orch status`, `orch read`, `sleep` or scheduled wakeups. At a goal boundary, hand off to a fresh session instead of carrying the context.

## Production and verification

Generate review contracts with `orch contract new --reviews <author> --diff <range>` and add only focus text.

Write finite acceptance criteria and Head decisions before production. Contracts specify scope, permissions, plan, tests and result format; each worker completes the authorized plan and checks in one handoff. Workers do not resolve missing Head design decisions. Read [advanced procedures — contracts and DAG](references/advanced.md) before creating a run, contract, DAG or goal.

One writer per checkout. Parallel writes require independent deliverables, disjoint globs, a locked interface, worker-cap compliance, and isolated worktrees; shared configuration belongs to one writer. If isolation is unavailable, keep writes serial. Read [advanced procedures — parallelism and integration](references/advanced.md) before parallel writes or merging worktrees. Integration must be verified again.

An author cannot independently verify their own work. Critical verification must use another model family. Gemini can never be the sole verifier or the adversarial reviewer. Tests/self-review support evidence; they are not independent review.

Mechanical checks gate other reviews. Critical review is required for auth/permissions/secrets, data/migration/schema, public interface changes, diffs over 200 lines, and the deploy path. It is optional for docs-only changes, tests-only changes, and small `orch do` changes that passed their `--test` and scope check. When review applies, code gets critical (different family) and docs/UI get neutral; when both apply choose critical. Full requires critical and neutral when a user-facing surface changed. Full+ adds the second critical and adversarial lanes. Every independent lane uses a fresh pane, reuses applicable evidence by path with current inputs, and makes fresh independent judgments without the author’s judgments. Read [advanced procedures — verification lanes and adjudication](references/advanced.md) before assigning or accepting reviews.

`partial` means the acceptance criteria are not met. Met acceptance with follow-up notes is `done`. A blocked or partial integrate or deploy result carries `stop_cause: gate|decision|env|ci|tool`.

Accept findings only when reproduced or proven, not by model vote. Record confirmed defects, plausible risks, unfounded concerns and resolutions in findings.md. Finish when the original criteria and required checks and reviews pass. For an evidenced unmet criterion or change-caused regression, fix and rerun the affected checks and lanes. Allow at most two fix iterations per plan. After that, report blocked unless new evidence supports a changed diagnosis and revised instructions; escalate at most once within the existing budget.

## Mandatory operational references

- Before accounts, capacity retry, fallback or layout work: read [advanced procedures — accounts, recovery and layout](references/advanced.md).
- Before goal compilation, budgeting, admission or resumption: read [advanced procedures — goals](references/advanced.md).
- Before measuring usage, interpreting savings, or uninstall/reinstall: read [operations](references/operations.md). Missing coverage is never zero; provider identity is not proof of Head ownership.
- For technical rationale read [design](references/design.md); [decisions](references/decisions.md) wins over superseded design.

## Cleanup and report

Keep panes across active-goal turns. Close finished or stalled/unneeded owned workers promptly; wait/collect close finished panes automatically. Close only panes orch recorded for this run, never the user's or another Head's. Use unfocused placement; do not zoom or prompt panes directly.

At task/goal completion, failure, cancellation or early exit, call `orch run end` and report its removal confirmation. Report retained worktrees and their reason; do not remove unmerged/foreign worktrees. Read [advanced procedures — cleanup](references/advanced.md) before recovering orphaned runs or worktrees.

Before `orch run end` in a light or higher run, write the Head final report to `<run>/final.md` (same content as the chat report; Korean for a Korean user). Use `# title`, then `## 결론`, `## 한 일`, `## 검증`, `## 남은 위험` (`- [높음|중간|낮음] ...`), `## 확인할 것` (`- [ ] ...`); other headings are allowed. Keep it to conclusion first (1~3 sentences the user can act on alone), one page and two pages at most (~60 lines), at most 5 bullets per section, verification as outcomes only; do not include per-worker progress, review rounds, model or pane details. `orch run end` writes the concise `report.html` from it (`orch report --full` adds the run record), the cockpit Report view shows it, and it warns on stderr when final.md is missing or longer than 80 lines.

Report mode, keys/fallbacks/escalations, confirmed defects and fixes, plausible risks, unknowns and mechanical evidence. A successful technical review alone is insufficient for acceptance.
