# Advanced procedures

This guide is mandatory when a trigger in [the entry point](../SKILL.md) applies. Technical design history is in [design](design.md), and superseded decisions are marked in [decisions](decisions.md).

## Flow (Head)

```bash
orch run new --text "<original request>" --mode full --playbook feature
# write ~/.orch/runs/<id>/acceptance.md, decisions.md
orch contract new impl --role produce --model claude-high-l      # fill in the template
orch spawn --model claude-high-l --name impl --role produce --purpose mech-impl  # contract carries a complete plan
orch prompt impl
orch wait impl                 # judged by the status line in the result file -> finished panes close immediately
orch spawn --model codex-high-l --name crit --role verify-critical --reviews impl
orch prompt crit && orch wait crit
# If concurrent writers created worktrees: orch merge --test "<repo canonical affected check>" (merge, test, remove)
orch run end                   # close all remaining panes and confirm removal
```

Use the repository's canonical affected check once on the final tree; do not substitute the full suite.

## DAG and effect measurement

The `orch stats` section `by Head family` groups pane workers by Head family, worker family and key within the requested window. Older runs without a recorded Head family appear as `unknown`. The JSON equivalent is `by_head`.

```bash
# write nodes (contracts) and dependencies into ~/.orch/runs/<id>/dag.yaml
orch dag check && orch dag run      # spawns ready nodes in critical-path order; finished panes close immediately
                                    # run: nodes are model-less gates, pane: false nodes go through orch ask (no row)
orch checklist --shuffle          # neutral-lane checklist template (full+ order shuffle)

python3 eval/run.py selfcheck   # self-check the eval set
python3 eval/run.py run         # 20 tasks: cross- vs same-family review, parallel vs single implementation -> eval/out/<timestamp>/report.md
python3 eval/run.py run --only delegate   # top-tier worker proxy (claude-high-m) vs lower-key orch ask/do: Head tokens, total cost, quality, rework, time
```

## Account (optional)

Pane workers default to `--account auto`: Codex and Claude launch through the resolved `cr codex` / `cr claude` executable when CR is installed. Orch supplies the catalog model and effort, Codex inline-screen flags, and worker context; CR selects and rotates accounts. Inherited `CR_LAUNCH_EMAIL` is cleared, and `CR_HOME` is carried through. Other providers and systems without CR use native startup. `--account cr` requires CR and a supported provider; explicit `--account same` passes the Head's login to the native CLI, and `--account hook` uses `ORCH_ACCOUNT_CMD`. One-off `orch ask` / `orch do` default to `auto`: with a cr registry they pick an account through `ORCH_ACCOUNT_CMD` or the bundled `orch-account-cr` adapter and rotate once on an authentication failure; otherwise they use the Head login (`same`).

CR launches keep unfocused owned panes, assign the worker name after detection, and check registration, readiness, and folder trust. Failed launches clean up their owned pane. Model fallback stays on CR for supported providers and leaves account rotation to CR; it does not invoke the legacy account hook. To select accounts through the optional hook instead, wire an adapter into `ORCH_ACCOUNT_CMD` and use `orch spawn --account hook`. An adapter for the cr registry ships inside the skill at `skill/scripts/orch-account-cr`. With registry priority `custom`, the hook selects usable accounts by ascending nonzero rank (zero or missing ranks last), then email local part and full email, regardless of capacity mode. Other priorities retain the legacy headroom order: minimum of 5h and weekly remaining descending, then weekly remaining descending. It only reads the cr registry, and it aligns the chosen account's home with global instructions, skill and hook links, and Codex hook trust state (it never overwrites existing files).

## Layout

```
+--------------+-----------------------------+
|              | worker 1                    |
|   Head       +-----------------------------+
|   1/3        | worker 2                    |
|   full       +-----------------------------+
|   height     | worker 3 (same height)      |
+--------------+-----------------------------+
```

`orch` only closes panes it spawned. If a tab has a user pane, it stops spawning.

The Head tab holds at most terminal height / `ORCH_MIN_ROW_HEIGHT` (default 2) worker rows (minimum 1, maximum `ORCH_MAX_ROWS`, default 20). Additional workers use unfocused overflow tabs, stacked in equal full-width rows with the same per-tab row cap. `ORCH_MAX_WORKERS` sets the live pane-worker cap per run (positive integer, default 12); ready DAG workers queue at that cap. Goal admission budgets still apply separately. `orch layout` rebalances all owned tabs, and closing the last worker in an overflow tab removes that tab.

A finished worker's pane closes even if the Head never calls `orch wait`: `orch spawn` starts one reaper per run (`orch __reap`, log in `~/.orch/runs/<id>/reaper.log`) that closes a pane once its result file has a status line and the agent has stopped working, then exits when the run has no live workers.

The Herdr cockpit is available at https://github.com/takealook97/herdr-cockpit.

# Detailed operating procedures

## 0. What the Head spends (priority order)

The Head usually runs on the top-tier model (fable, opus high, astra, sol high); workers run on cheaper keys. Spend in this order: **(1) Head tokens and Head context → (2) total tokens → (3) wall-clock time.** When token cost and time conflict, pick tokens; put time first only while the user is waiting on the result.

- The Head's job is **judgment and review**: decomposition, design decisions, trade-offs, accepting results, talking to the user.
- **Execution goes to a lower key**, whatever its length, when it needs no top-tier judgment along the way (length picks the channel, not the owner: see "Which channel" in section 1): multi-file reading, log or long-document analysis, research, specified implementation (even 1-2 files), writing tests and fixing failures, build/lint/type errors, mechanical refactors, dependency bumps, clear-intent merge conflicts, git mechanics, scripts and bulk file processing, doc/commit/PR drafts, image iterations.
- When execution exposes a judgment call, settle it and delegate revised instructions; task size and conversation context do not transfer execution to the Head.
- Everything the Head reads or runs stays in its context for the rest of the session. A worker's context is thrown away when it finishes. So "how long would it take me" is the wrong question; ask **"does this need top-tier judgment?"**

## 1. Modes and thresholds

Estimate within 30 seconds of receiving the request.

| Symbol | Item |
|---|---|
| E | Head judgment effort: decisions, decomposition, and review the Head itself must do (execution handed to `orch ask`/`orch do` does not count) |
| F | Number of files changed, module boundaries |
| P | Number of independent, non-blocking subtasks that clear the delegation break-even point |
| U | Can the acceptance criteria be pinned down one sentence at a time right now |
| R | Can it be reverted immediately with git |
| H | High-risk marker |

| Mode | Condition | Flow |
|---|---|---|
| direct | All of: E <= 10 calls/5 min · F <= 2 files, one module · P <= 1 · U pinned · R immediate · no H | No run, no panes. The Head decides; all execution goes to `orch ask`/`orch do` (section 0). Tests run once through `orch test` |
| light | Exceeds direct, but F <= 5, 1-2 modules · U pinned · R possible · no H | 1 producer (parallel if P >= 2) + 1 independent verification lane when the risk-based rule requires one (section 5). A single producer can be `orch do`; a verification lane is still a pane worker of a different family |
| full | Any of: F > 5 or 3+ modules · P >= 3 · U needs investigation to pin down · R is cumbersome | Investigate -> (Head design) -> produce -> verification lanes -> integrate |
| full+ | Any H applies | full + design challenge + 2 critical lanes from different families + an adversarial lane |

H: auth/permissions/secrets/encryption / data deletion, migration, schema, backup / money, payment, billing, usage calculation / core concurrency structures / production config, deploy pipeline, externally published output / the user asks for "thorough, complete verification".

In full, the neutral lane is required only if user-facing output (docs, UI, CLI text, API surface) changed.

light's verification lane is risk-based: the Head runs the tests with `orch test`, and **1 critical lane** (a different family) is required for auth/permissions/secrets, data/migration/schema, public interface changes, diffs over 200 lines, and the deploy path. It is optional for docs-only changes, tests-only changes, and small `orch do` changes that passed their `--test` and scope check. When review applies, code gets **1 critical lane** and docs or user-facing output gets **1 neutral lane** (`gemini-medium-m`); if both apply, use critical.

**Delegation rule (cost, not time).** Hand a subtask to a lower key when all of these hold:

```
work the Head would do itself (reading + editing + trial and error)
    >>  instruction + returned report
and  no top-tier judgment is needed mid-task
and  the Head can review the result briefly (summary, diff stat, test result)
```

Length alone never keeps a task with the Head. If evidence is insufficient, request a focused worker report and inspect the primary evidence needed for judgment.

**Which channel:**

Before new research, run `orch recall "query"` to search prior answers and results (add `--all-repos` to search beyond the current repository). `orch ask` reuses successful answers for an identical question, model, output cap, and code state; use `--fresh` to force a new answer. Cache lifetime defaults to seven days; `ORCH_ASK_CACHE_TTL` sets hours, and `0` disables caching. Only asks are cached.

| Situation | Channel |
|---|---|
| One bounded read-only question expected to finish in under 5 minutes (search, trace a call path, summarize a log or doc) | `orch ask --model <key> "..."` |
| One bounded execution task with owned files expected to finish in under 5 minutes (implement a specified change, fix a failing test, draft a doc) | `orch do --model <key> --own '<globs>' [--test "<cmd>"] "..."`; add `--background` and keep judging, then `orch wait task-N` |
| Only need to know whether tests/builds pass | `orch test "<cmd>"` (no model; exit code, failing names, capped excerpt) |
| Work expected to take 5+ minutes or of unknown length (a whole phase, fix-and-retest loops, broad research), parallel pieces, work the user wants to watch, and **every independent review or verification, read-only included** | pane workers: `orch run new` -> contract -> `orch spawn` (section 2) |

Inside Herdr the user watches panes, not `orch ask`/`orch do`; a long pane-less task looks like orch doing nothing. When unsure whether a task will finish in 5 minutes, use a pane. An independent review is a verification lane even when it only reads: don't run it as `orch ask`. Inside Herdr, `orch ask`/`orch do` add a `hint:` line to the report when a task ran 5+ minutes without a pane; treat it as a misrouting and send that kind of work to a pane next time.

**Parallel split floor:** splitting one job into parallel pieces is still worth it only when each piece takes 5+ minutes, the owned files don't overlap, and the interface is locked. Historical small-fixture observations suggested overhead; 5 minutes remains an operational heuristic, not an established break-even point. That floor applies to splitting, not to handing a whole task to a single cheaper worker.

Adjustment: if scope turns out small, downgrade immediately and close unneeded workers. Upgrade if H surfaces, criteria shift, or the same defect appears twice. Record it with `orch run mode <mode> --reason "..."`.

Work coming from `/goal` or another command follows the same rule. A command sets the goal and iteration style; this document decides who does it. If a command instructs a subagent, parallel agents, or a Workflow, run it through `orch` instead: a single read-only subagent maps to `orch ask`, a single writing one to `orch do`, and parallel or long-running ones to pane workers.

## 1a. Goals (`/goal`)

Codex 0.162 skips UserPromptSubmit for the native `/goal <objective>` command. Its PreToolUse guard reads goal events from the rollout transcript and blocks the first tool call until an orch goal is frozen for the Head pane; a draft does not suffice. During compilation it permits orch goal/help/models/status commands and edits under ORCH_HOME. The `codex-prompt` hook still covers plain prompts that start with `/goal` text. Claude transcripts have no such goal events and are unaffected.

Compile a `/goal` before starting work: run `orch goal new --text "<goal verbatim>"` (or `--request FILE|-`), fill the printed `goal.md`, then run `orch goal freeze`. Claude UserPromptSubmit and Codex plain-prompt hooks remind Heads to do this inside Herdr when no goal is active. Trust the new `codex-prompt` hook once in Codex `/hooks`; agy has no prompt hook.

The goal file has `## Request`, `## Criteria`, `## Non-goals`, `## Scope`, and `## Budget`. Use 1–8 numbered criteria, each immediately followed by an indented `- check: <shell command>` line. Every criterion must be finite and checkable; open-ended words such as `perfect`, `everything`, `all remaining`, `완벽`, and `끝까지` are rejected. Scope is one absolute or `~/` glob per bullet (`**` includes subdirectories). Budget bullets are `hours: 4`, `max-workers: 20`, and `fix-rounds: 2` by default. The template is deliberately incomplete until criteria and scope are filled. Edit the existing template sections in place; do not append a second document. Checks must be shell commands that exit 0 when met, not prose or inline `(check: ...)` annotations. Checkbox and bullet criteria are rejected. Budget must set numeric hours and max-workers; an open budget is not allowed. Freeze errors include the expected format so agents can correct the file directly.

```markdown
## Criteria
1. The requested behavior passes its regression test
   - check: <repo canonical affected check>
## Scope
- ~/Projects/example/**
## Budget
- hours: 4
- max-workers: 20
- fix-rounds: 2
```

Freeze closes the criteria list and hashes its text and checks. Do not amend criteria during execution: end the goal and start another to change them. `orch goal status` shows elapsed time, admitted spawn/do reservations in goal.json, fixes per shard, and backlog size; it fails loudly if criteria changed. New runs and ad-hoc task runs automatically link to the active goal of the Head pane. The worker cap counts admitted spawn/do in `goal.json`, reserved at admission and refunded if spawn/do fails before starting. `run new --goal` must name an existing goal.

Pass `--serves N[,M]` on every spawn and do. Work without an existing criterion is refused. Put discoveries outside the list in `orch goal note "..."`; report `backlog.md` at the end without working those items. DAG nodes may specify `serves: [1, 2]` and `fix_of: api`. Fix work uses `--fix-of SHARD`; spawn names such as `fix-api` or `fix2-api` also count against the shard's cap. Once the cap is used, mark the shard blocked, note it, and report it. Fallback respawns do not spend another fix round. Ask and test remain free and do not count toward the worker limit.

Run `orch goal check` in the project working directory. Each criterion command runs through `sh -c` with a ten-minute timeout. Exit codes: **0** goal met; **1** a check failed; **2** no active goal or bad file; **3** goal stopped because the hours or worker budget was reached; **4** criteria tampered. At exit 3 stop starting work, report results and backlog, and ask the user whether to extend. Only after the user agrees, run `orch goal extend --hours N --max-workers N --reason "user: <approval>"`; limits are increased and the reason is logged. `orch goal end` ends the goal and prints its backlog.

Claude and Codex Head hooks restrict Claude Edit, Write, MultiEdit, and NotebookEdit and Codex `apply_patch` edits (including shell heredoc patches) to frozen Scope globs, always permitting `~/.orch`, `~/.claude`, `/tmp`, and `/private/tmp`. Other Bash writes are not checked. These guards are speed bumps, not a security boundary; the Head still owns scope and user approval. `ORCH_HEAD_DIRECT_MAX_LINES` is an experiment switch for small single-file edits; it is off by default, and the rule that the Head executes nothing stands until measurement decides.

## 2. Flow

```bash
orch run new --text "<original request verbatim>" --mode full --playbook feature   # prints the run id, ~/.orch/runs/<id>/
# Head fills in acceptance.md and writes decisions.md (interfaces, names, file-level plan) and each contract plan
orch contract new impl-api --role produce --model claude-high-l      # contract template -> fill it in
orch spawn --model claude-high-l --name impl-api --role produce --purpose mech-impl --worktree ../wt-api  # contract carries a complete plan
orch prompt impl-api                                          # send only the contract path and result path
orch wait impl-api                                            # judged by the status line in the result file; auto-falls back on capacity exhaustion
orch collect impl-api                                         # checks results + owned-file scope (a violation is a failure)
orch spawn --model codex-high-l --name crit-api --role verify-critical --reviews impl-api
...
orch run end                                                  # close every pane and confirm removal
```

- full+: when a design stage ran, run a design challenge (different family from the Head; spawn with `--author-family head`) before any produce worker starts. Default to `codex-high-l` for an Anthropic Head and `claude-medium-m` for an OpenAI Head. Use `codex-high-m` or `claude-high-m` for complex designs.
- A regular produce or integrate spawn warns when the run has three or more current producers or integrators, all from the recorded Head family. The count excludes lost, failed and replaced workers.
- To spawn several workers at once, call spawn repeatedly, then wait on all of them together with `orch wait a b c`.
- If there are multiple pieces with dependencies, **delegate as a DAG.** Write `dag.yaml` in the run directory, then `orch dag check` -> `orch dag run`. It spawns nodes whose inputs are ready, in order of longest critical path, closes finished panes, and skips downstream nodes whose dependencies aren't done (the mechanical lane is the gate). A DAG uses a node's `reason` field where the equivalent spawn would require `--reason`, including inline critical reviews. Nodes that have already started according to readable saved state are exempt on resume. If interrupted, calling `orch dag run` again resumes it. Check status with `orch dag status`.

  ```yaml
  nodes:
    - {name: recon-api, model: codex-low-h, role: recon, purpose: explore}
    - {name: impl-api, model: claude-high-l, role: produce, purpose: mech-impl, needs: [recon-api], worktree: ../wt-api}
    - {name: mech-api, run: "<repo canonical affected check>", role: verify-mech, worktree: ../wt-api, needs: [impl-api]}
    - {name: crit-api, model: codex-high-l, role: verify-critical, reviews: [impl-api], needs: [mech-api]}
    - {name: neu-api, model: gemini-medium-m, role: verify-neutral, reviews: [impl-api], needs: [mech-api]}
  ```
  Contracts default to `contracts/<name>.md`. `reviews` also implies `needs`. Output the Head wrote is `author_family: [head]`. A `run` node has no model or contract: orch runs the command in its `cwd`/`worktree`, writes the summary as its result file, and fails the node (skipping everything behind it) on a nonzero exit. A `pane: false` node (recon or verify-* only) runs its contract through `orch ask` and saves the final message as its result file. Neither takes a row, and neither can be reviewed.
- The Head tab keeps at most terminal height / `ORCH_MIN_ROW_HEIGHT` (default 2) visible worker rows (minimum 1, maximum `ORCH_MAX_ROWS`, default 20). Further pane workers use unfocused overflow tabs, stacked in equal rows with the same per-tab row cap. `ORCH_MAX_WORKERS` sets the live pane-worker cap per run (positive integer, default 12); only that cap queues ready DAG workers, in critical-path order. Closed/lost workers and nodes without panes do not count. Goal admission budgets still apply separately.
- **A finished worker pane must be closed immediately.** orch guarantees this without the Head: `orch spawn` starts a per-run reaper that closes a pane as soon as its result file has a status line (and the agent is no longer working), and exits when the run has no live workers. `orch wait` also closes the pane the moment it sees the status line and confirms removal. Same for `orch collect`, fallback, and `orch run end`. Panes are never reused; the next contract gets a new worker. A worker that stalled with no result (`idle-no-result`) is also closed right away with `orch close <name>` once you've made a judgment call.
- Don't read a worker's conversation transcript. Use `orch read` only when the result file is missing or something is stuck.
- Run `orch wait` in the foreground by default. While the user is waiting for progress, keep it in the foreground; do not send it to a background task. Never detach it with `&`, `nohup`, or `setsid`: a detached process fails the Head identity check and exits at once.
- **Head token hygiene.** Each Head request re-reads the whole context (measured: 72.6% of delegating-turn weighted units came from requests at >= 400k context; 5% of requests batched tools). Batch independent inspection calls as parallel tool calls in one request. Read only the result's `summary:` line and the report `orch collect`/`orch do` prints; a successful `orch do` report includes the net unified diff when added+deleted lines are at most 60 (`--diff-lines N` sets the threshold, 0 disables; binary files appear by name only), so judge from the summary, diffstat, included diff and test result, and put any extra evidence you will need into the contract instead of re-inspecting. Chain `orch spawn ... && orch prompt ... && orch wait ...` in one command and wait once in the foreground (`--timeout 570000` under a 10-minute tool limit); a timeout line reads `<name>	timeout	<working|idle|blocked|unknown>; rerun: orch wait <name>`, so rerun that command. Never poll with `orch status`, `orch read`, `sleep` or scheduled wakeups. At a goal boundary, hand off to a fresh session instead of carrying the context. Run tests with `orch test`, not raw, so full logs stay out of your context. For short work, prefer `orch do` over a hand-written contract (orch fills the scope, report format, and done condition).
- `agent-blocked`, `idle-no-result`, and `timeout` are unresolved. Check with `orch read`, then choose among extending, `orch fallback`, or reassigning. Don't answer an approval question that falls outside already-granted scope; escalate it to the user.

## 3. Contracts

Pane workers need a contract; `orch ask`/`orch do` do not (their flags and requirement text are the contract). Fill in the template `orch contract new` produces. If a required section (Goal, Inputs, Scope, Permissions, Deliverables, Result report) is missing, `orch prompt` refuses. For produce and integrate contracts, a missing, empty or placeholder-only Plan section triggers a warning and the prompt proceeds. The warning says to write the steps (file, function, change, test) so a low-effort key can do the work.

Each run has `knowledge.md` for verified reusable facts with sources. Workers may put at most eight facts in the optional `## Reusable facts` result section; orch merges them on done/partial completion, deduplicates them and records their worker source. The Head curates this file. Pane and inline DAG prompts automatically reference existing results for the node's explicit `needs` (including `reviews`). Non-verifier prompts also reference run knowledge; `verify-*` lanes receive no automatic knowledge reference or undeclared author results, preserving independent verification.

- **Write it to be self-contained.** Even if a fallback starts fresh on a different model or account, the contract alone must be enough to do the work.
- Hand over **paths** (files, line ranges, commit hashes), not inline content.
- **Every handoff carries a plan written like a `/plan` handover document**: pane contracts in `## Plan`, `orch ask`/`orch do` in the requirement text. Ordered steps; for implementation each step names the file, the function and its signature, the exact change, the edge cases, and the test that proves it; for recon, verification, and docs each step names where to look, what to check or claim, and how the finding is proven. A plan this tight is what lets cheaper keys such as `codex-high-l` (sol, effort low) do the work; if you can't write it, the judgment isn't done yet: settle it first, or hand the open question to a stronger key explicitly.
- Give `Owned files (glob)` exclusively. If read-only, write "none". `orch prompt` refuses a contract whose explicit base commit does not resolve to a commit. `orch collect` diffs changes since the base commit and fails anything outside scope, with three exceptions: directories of worktrees orch recorded are ignored; in a shared checkout, paths owned by another pane worker or `orch do` task active there at the same time are listed as attributed and not counted; and a non-producer role in a shared checkout gets a recorded `scope_warning` instead of a failure for what remains.
- In a vat workspace, a child repository's worktree outside the workspace cannot run workspace-dependent `vat` or `make check` commands ("not inside a vat workspace"). Specify the original checkout as the check location, or require the worker to record the unavailable check in its result.
- Join checks and commits with `&&`, never `;`: a failed check must stop the commit.
- Keep repository rules and scripts the same for every worker. Do not add orch-specific branches: orch is one person's local tool.
- After a contract has been prompted, a changed contract requires closing the worker and spawning a new name. Prompting identical content is an idempotent no-op; a changed or unknown original contract hash is refused.
- Write down `Allowed evidence sources`. Unrelated Slack or external-connector searches are forbidden.
- Forbidden under Permissions: deploy, external writes, git push, out-of-scope edits, re-delegation.
- If a worker needs a new decision, it goes under "Blockers". The Head folds it into decisions.md and updates any affected contracts.
- **Integrate and deploy preflight.** Before spawning an integrate or `deploy*` contract, the Head checks these and writes the answers into the contract: dependencies installed; the pre-push CI time limit; free disk against expected writes; the commit author condition; explicit push/deploy authority from the user.
- **`stop_cause`.** A result of role `integrate` (or a contract named `deploy*`) with status blocked or partial adds `- stop_cause: gate|decision|env|ci|tool` (gate = a standing gate or approval, decision = a missing Head decision, env = environment, ci = CI or hooks, tool = a tool fault). `orch stats` reads it read-only; a missing line is not counted.
- `partial` means acceptance is not met. Met acceptance with follow-up notes is `done`.
- Keep the result's `summary:` line within three lines, and for verification lanes ask for findings sorted by severity with only the top items (for example 10) and their repro evidence in the summary; the rest goes below.

## 4. Model placement (by purpose, chosen per contract)

`orch models` shows the tier ladders and resolved CLI arguments. The families are OpenAI (`codex-*`), Anthropic (`claude-*`), and Google (`gemini-medium-m`).
Use the same keys for `orch ask`, `orch do`, and `orch spawn`. Pick the cheapest qualified key. Use Luna, Haiku, Terra, and Sonnet freely when qualified. The cost gate starts at Sol and Opus. Choose them upfront for clearly harder work. The contract determines which provider fits and the expected duration determines the channel.

| Purpose | Primary | Conditional alternative | `--purpose` |
|---|---|---|---|
| Bounded text or web lookup and straightforward extraction on the Claude path | `claude-low-h` | evidence needs interpretation → `claude-medium-m` | explore, extract, web |
| Broad file/symbol search, bulk classification, translation | `codex-low-h` | ambiguous classification criteria -> `claude-medium-m` | explore |
| Evidence extraction, log/test-failure analysis, data extraction | `codex-low-h` | tangled root-cause candidates or schema interpretation -> `codex-high-m` | extract |
| Web, long documents, PDFs, reading images/screenshots | `gemini-medium-m` | deep technical interpretation -> `claude-high-m`; visual detail -> `claude-medium-m` | web |
| Condensing large or conflicting evidence for the Head, root-cause hypotheses | `claude-high-m` | -- | synthesis |
| Drafting interfaces/schemas | `codex-high-m` | wide blast radius -> `claude-high-m` | impl |
| Scoped known fixes (including tiny one-file edits), constrained writing and mechanical extraction | `codex-medium-m` | Sonnet if qualified → `claude-medium-m` | mech-impl |
| Planned implementation: the contract specifies expected behavior, affected interfaces or files, and the acceptance check (features, bug fixes with a known cause, test code, mechanical edits) | `claude-high-l` (alternate `codex-high-l`) | qualified Terra or Sonnet for narrow fixes | mech-impl |
| Implementation where the worker still has to choose the approach or find the cause | `codex-high-m` | Needs `--reason` | impl |
| Hard implementation/debugging (concurrency, performance, security, complex state, flaky repro) | `claude-high-m` | reliable repro, localized cause -> `codex-high-m`; both keys need `--reason` | hard-impl |
| Alternative implementation/design (for comparison) | `claude-medium-m` | primary is Anthropic -> `codex-high-m` | alt |
| Docs, reports, research synthesis | `claude-medium-m` | deep technical content or conflicting sources -> `claude-high-m` | docs |
| Short summaries, changelogs | `codex-medium-m` | -- | extract |
| Data analysis | `codex-high-m` | ambiguous interpretation or causal judgment -> `claude-high-m` | analysis |
| Merge/integration mechanics | `codex-medium-m` for clean Git mechanics; `codex-high-l` for textual conflicts | semantic conflicts -> `claude-high-m` | integrate |
| Frontier reasoning | `codex-top-m` or `claude-top-m` for bounded design, analysis or review | `codex-top-h` or `claude-top-h` for substantial ambiguity or deep reasoning in design, analysis or review | explicit selection; never implementation or integration |
| Image generation | `codex-high-m` (Codex image_generation) | -- | image |

Design is the Head's job: the Head writes decisions.md and the plans in each contract. A worker may condense evidence for it, never decide it.

Model defaults and overrides: [canonical generated catalog](../../README.md#model-catalog).

Capability tiers increase as Luna → Terra → Sol → Astra and Haiku → Sonnet → Opus → Fable. Effort is a separate setting. Use Terra or Sonnet for implementation that fits their capabilities. Prefer Opus low (`claude-high-l`), with Sol low (`codex-high-l`) as the alternate, when the plan specifies expected behavior, affected interfaces or files, and the acceptance check. This preference holds whatever the Head vendor; the worker's actual author family picks the critical reviewer: Claude-authored work gets Sol low (`codex-high-l`), or Sol medium (`codex-high-m`) for a named deeper review, and Codex-authored work gets Sonnet (`claude-medium-m`), or Opus medium (`claude-high-m`) for a named deeper review. Use qualified Terra or Sonnet for narrow fixes. Return plan gaps to the Head and select higher effort only for a named unresolved reasoning need. Sol medium (`codex-high-m`) and Opus medium (`claude-high-m`) need `--reason` naming the reasoning the plan cannot settle when they produce, integrate, critically review or run `orch do`; orch refuses them without it. Choose the family by what the contract needs, never by the Head's own family; orch records the Head family and warns when every producer in a run shares it. Diagnose a first ordinary test failure at the selected effort. Select Astra or Fable explicitly when the contract warrants a frontier model. Frontier keys are reasoning-only (design, analysis, review): orch refuses them for produce and integrate roles, implementation purposes and `orch do`. A user request for a stronger model applies to those reasoning lanes and never moves implementation onto a frontier key. Use medium (`codex-top-m` or `claude-top-m`) for bounded reasoning and high (`codex-top-h` or `claude-top-h`) for substantial ambiguity or deep reasoning. Prefer Haiku high for new read-oriented work. Relative cost labels are planning guidance. Claude model IDs in the catalog and new records show the effective effort when the ID has the catalog version format. Capacity recovery uses the selected CLI route and account pool.

Use these purpose chains for recovery.

| Purpose | Chain |
|---|---|
| explore | Luna → Haiku → Terra → Gemini |
| extract | Luna → Haiku → Terra → Sonnet → Sol medium |
| web | Gemini → Haiku → Sonnet → Opus |
| mech-impl | Sonnet → Terra → Opus low → Sol low |
| verify-mech | Luna → Sonnet → Sol medium |

On confirmed capacity exhaustion, Sol low and Opus low can replace each other when eligible. Terra skips Luna. Legacy aliases count as the same attempted key. Haiku is confined to read-oriented fallback chains. Astra and Fable require explicit selection, and orch refuses them for produce and integrate roles, implementation purposes and `orch do`, including on fallback or respawn. If account or session recovery cannot restore a frontier worker, it reports blocked and a replacement key requires explicit authorization.

**Transient model capacity**. A stopped Codex or Claude worker retries in the same session after 20, 40, 80, 160, then 300 seconds (8 retries by default, configurable with `ORCH_CAPACITY_RETRIES`). Both `orch wait` and the detached reaper resume pane workers, with a shared reservation preventing duplicate sends. Direct `orch ask` and `orch do` keep their explicitly selected key and resume within the original task timeout when a session ID is available. The reaper only resumes existing sessions.

**Codex content blocks**: "This content can't be shown" (Codex `cyber_policy`) is a provider safety stop. orch treats it as terminal: no resume, no rephrased continuation, no automatic or manual `orch fallback`, and the worker or task status reads `content-blocked`. The Head or user decides what happens next. orch also reads the worker's Codex rollout (`<CODEX_HOME>/sessions/…/rollout-*.jsonl`, found by a user prompt of its own that starts with the worker's prompt marker and names its contract path): a last turn that ended in a cyber_policy or capacity `task_complete` error counts as the incident even while Herdr still reports the agent as working. Only genuine capacity stops keep their recovery path. An approval dialog or a quota screen still comes first.

**Stalled workers reach the Head**: the reaper nudges a prompted worker that stopped without a result (twice by default; `ORCH_IDLE_NUDGES`). It raises an alert when a worker sits at an approval dialog, hits quota, runs out of retries, ignores a nudge, or loses its pane. An idle Head is woken with an `[orch alert]` prompt (`ORCH_HEAD_WAKE=0` disables); a busy Head sees the alert in its next hook context. On an alert, inspect with `orch status` and `orch read <worker>`, then answer, fall back, or close; never leave the worker stopped.

**Capacity fallback**. `orch wait --fallback` and DAG pane workers can replace a worker after confirmed quota exhaustion or after transient capacity retries run out. CR handles account rotation for its supported providers. Native panes try an available account through the configured hook first, then pass the contract and prior evidence to a replacement pane. DAG nodes with `pane: false` can change keys on confirmed provider exhaustion within their original deadline. They reuse the same selection rules, including when a session ID is unavailable for a retry.

For a confirmed provider stop, orch prefers an eligible peer anywhere in the purpose chain (Luna and Haiku, Terra and Sonnet, or Sol and Opus). The purpose order selects the Sol effort when it offers both. Next it checks later keys in chain order, then earlier keys from a different provider. Mechanical recovery prefers eligible Sonnet before Sol. The lineage is capped and skips exhausted model identities across efforts, exhausted providers reported by CR, and candidates that would compromise reviewer independence. Manual fallback uses the forward chain after account handling. A quality failure calls for diagnosing the gap and revising the contract or explicitly choosing a more capable worker.

## 5. Verification lanes

Plan verification at the same time you assign the production work. An author's own tests or self-review are only supporting evidence.

| Lane | `--role` | Who | Input | Output |
|---|---|---|---|---|
| Mechanical | verify-mech | No model: a DAG `run` node (or `orch test`) runs the commands. `codex-low-h` only reads a failure the excerpt doesn't explain | Deliverables, commands to run | Commands, exit codes, output excerpts, failure list |
| Critical | verify-critical | A **different family** from the author (enforced via `--reviews`) | Original request, acceptance criteria, diff, mechanical results | Defect list (location, repro, severity) |
| Neutral | verify-neutral | `gemini-medium-m` (never given the author's self-assessment) | Original request, acceptance criteria, deliverables, evidence of actual behavior | Requirements checklist |
| Adversarial | verify-adversarial | A different family from the author, `gemini-medium-m` forbidden. Default `claude-high-m`; `codex-high-m` if the author is Anthropic | One concrete attack target | A counterexample or grounds for refuting it |

Default critical-lane placement: author OpenAI -> `claude-medium-m` (or `claude-high-m` if complex) · Anthropic -> `codex-high-l` (or `codex-high-m` if complex or full+) · Google -> `claude-medium-m` (or `claude-high-m` if complex). Critical reviewers on `claude-high-m` or `codex-high-m` need `--reason`. For QA, use the least costly review-capable key from a different family. Choose a stronger key when complexity, full+, or a confirmed missed defect warrants it.

| Mode | Mechanical | Critical | Neutral | Adversarial |
|---|---|---|---|---|
| direct | `orch test`, if needed | -- | -- | -- |
| light | yes (if there's something to run) | risk-based: required for auth/permissions/secrets, data/migration/schema, public interface, diff over 200 lines, deploy path; optional for docs-only, tests-only, small `orch do` changes that passed `--test` and scope check | when review applies, for docs/UI (critical wins if both) | -- |
| full | yes | yes | if user-facing output (docs, UI, CLI text, API surface) changed | optional |
| full+ | yes | yes, x2, different families | yes | yes |

In full, skip the neutral lane when the change has no user-facing surface; record the skip in the final report.

- **The mechanical lane is the gate.** If it fails, don't spawn LLM lanes; send it back for a fix. If it passes, spawn the rest concurrently.
- Every independent critical, neutral and adversarial review uses a fresh pane. Save the diff to `evidence/` and reference it and the mechanical result in the contract. Inline DAG support is a legacy API capability, not the default for independent reviews.
- Require evidence (file:line, repro command) for every finding.
- Build the neutral checklist template with `orch checklist` (generated from acceptance.md). For full+'s second judgment, shuffle the order with `orch checklist --shuffle`.
- The neutral checklist format is fixed: `| # | Acceptance criterion | Verdict (met/not met/cannot confirm from evidence) | Evidence location | Notes |` plus "added but not requested" and "confusing from the user's perspective". One verdict per item. For items confirmable by script, carry over the mechanical-lane result. In full+, shuffle the order and judge once more; the Head confirms the remaining items directly.

**Judgment**: the Head verifies every finding against primary evidence and sorts it into `findings.md` (confirmed defect / plausible risk / unfounded concern / resolved). Only a reproduced or proven finding counts as a defect. Reviewers have no veto. Passing the neutral checklist or a technical review alone is **not** sufficient for acceptance. Send defects to a fix worker and re-run **only the affected lanes**. Up to 2 fix iterations. A third attempt at the same plan is forbidden: two failures usually mean the plan is wrong, not the implementation. The Head classifies the cause and acts: design error -> back to design (revise decisions.md and the contracts); ambiguous requirement -> ask the user; environment problem -> report a blocker; worker capability -> escalate the key (section 4) and rerun once. Note plausible risks in the final report.

## 6. Parallelism

- Reads (investigation, review, verification) are always parallel.
- Writes are parallel only when **all parallel-write gates** pass: 2+ independent deliverables · owned-file globs don't overlap · the interface is already locked in decisions.md · concurrent writers <= the worker cap (`ORCH_MAX_WORKERS`, default 12). Otherwise, use a single sequential writer.
- Stages are not barriers. As soon as one piece's investigation finishes, start that piece's production; as soon as production finishes, start that piece's verification.
- One writer per checkout. `produce`/`integrate` workers and `orch do` automatically use a new Git worktree when that checkout already has a live writer, including writers of other Heads and backends. Worktrees start at HEAD; dirty source changes are not copied. `--worktree DIR` selects a worktree explicitly; `--no-worktree` (DAG: `worktree: none`) opts out of automatic isolation. Shared files (config, lockfiles, schema) belong to a single worker.
- Collect commits in-scope worktree changes for done/partial workers; `orch do` commits successful in-scope changes when it finishes. Use `orch merge [name...] --test "CMD"` to merge finished branches (refused while another writer is live in the source checkout unless `--force`) into their source checkout, run integration checks through `orch test`, then remove the worktree directories and branches. `--keep` retains them. Only worktrees orch created are committed, merged or removed; an existing `--worktree` path stays a plain cwd. Dirty overlapping files refuse the merge; conflicts are aborted; a failed integration test leaves every worktree for inspection. Even if per-piece verification passed, run full verification after integration. A clean merge needs no model.
- `orch run end` uses actual Git ancestry to recognize merged work even when the recorded merge flag is stale. Run end, merge cleanup, and GC require the source HEAD to be attached to a branch. They verify a linked worktree’s recorded branch and that its actual HEAD is included in the source checkout’s HEAD. For missing worktree directories, cleanup still verifies the recorded branch’s ancestry and can remove a matching stale Git registration. Live or unverified writers, foreign or symlinked paths, branch mismatches, tracked changes, untracked files, and unknown ignored content such as `.env` are retained with reasons. The only disposable ignored entries are directories at the worktree root named `node_modules`, `.next`, `.nuxt`, `.svelte-kit`, `.turbo`, `.cache`, `.build`, `build`, `dist`, `target`, or `__pycache__`. A file or symlink with any of those names is retained. Cleanup walks these directories without following symlinks and keeps the worktree if it finds a nested `.env`, `.env.*`, or `.git` entry or cannot read a directory. Cleanup uses regular `git worktree remove` without force and never runs `git clean`.

## 7. Cleanup and reporting

- Disk retention defaults to 7 days (`ORCH_RETENTION_DAYS`; 0 disables it). `orch gc --disk` first sweeps recorded automatic worktrees from closed runs. It defers unverified pane writers without contacting the pane backend and leaves active runs, explicit worktrees, and existing user checkouts outside the sweep. Deferrals are reported while retention proceeds for eligible records. Retention compacts old closed runs and ended goals, deletes old ad-hoc runs, test logs and cache entries, and preserves metadata, Markdown, locks and retained worktree state. Head invocations trigger detached cleanup at most daily; `ORCH_AUTO_PRUNE=0` disables that trigger. Keep toolchains, virtualenvs, caches and build outputs in a task-specific directory under `$TMPDIR` outside the checkout and `~/.orch`, with only small evidence excerpts under `~/.orch`. Before finishing, remove known disposable artifacts you created in the checkout and in your task-specific temp directory. Preserve foreign, shared, and unknown paths, and report any generated artifacts left behind. Measurements, backups and hook-debug logs are excluded.
- Use fresh, unique run/task-scoped container names, image tags, Compose projects, builders and cache paths. Never overwrite, reuse or adopt preexisting user or shared identifiers. Immediately after each creation and before the next action, record run/task ownership, exact IDs or paths, and runtime endpoint/context in an authorized manifest or, when manifest writes are prohibited, in existing captured command/output logs. Use run/task labels where supported. The one-off evidence directory is a reference and grants no write rights. Read-only roles retain existing permissions. Start resource-creating verification only when those permissions cover creation and cleanup.
- Before every deletion or stop, match the actual endpoint/context and target ownership against creation evidence. Enable auto-remove only after inspecting the exact immutable image ID and effective runtime mounts and proving it will delete no volumes, including implicit anonymous volumes from image `VOLUME` declarations. Launch using that exact inspected ID. If proof is missing or launch would use a mutable tag or a newly pulled different image, leave auto-remove disabled and remove containers manually by exact ID without volume-deletion options.
- Record existing image IDs on the target endpoint/context before each build. Remove an image by exact ID only when the pre-build record and build evidence prove the task newly introduced that ID, no running or stopped container references it, it has no shared or other tags, and it is outside the requested deliverables. Preserve preexisting, deduplicated, and unknown IDs and any tags whose removal could delete those images. Tag removal can delete the underlying image. Use recorded builder identifiers and cache paths for owned dedicated builders and caches. Implicit current or default builder selection is forbidden. Preserve deliverable files and images, preexisting or shared services, resources of unknown ownership, all volumes and bind data. Volume deletion, global pruning and force-deletion flags are forbidden.
- When task use ends, workers must personally ensure all containers they started on a local engine or local VM are gracefully stopped and removed by exact ID without force or volume deletion. This includes containers started indirectly by tests, Compose, or dedicated builders and applies even to containers requested as deliverables. Use exact-ID stop and removal unless eligible auto-remove already removed the container after graceful stop. Before reporting success, record a successful query of the same local runtime and endpoint/context that includes stopped containers and confirms every ID is absent. Runtime errors or an unreachable runtime leave absence unverified. This policy grants no remote cleanup rights.
- Report removed, retained, failed and unverified resources in Artifact cleanup with exact IDs or paths and applicable runtime context. Normal and review results and compact ask/do replies include the local container outcome within their existing output limits. Use `none` only if the worker started no local containers, `removed-verified` only if all are confirmed absent, `blocked` if any are known to remain, and `unverified` if absence cannot be established. For blocked or unverified cleanup, report the IDs available, context, and reason. Report blocked or partial and withhold `status: done` and any success summary.
- Mandatory local container cleanup applies on success, failure, partial completion and cancellation whenever execution permits. Other disposable resource cleanup is best effort. Timeout or SIGKILL can prevent cleanup and reporting, and containers can survive CLI exit. Treat interrupted execution as unsuccessful and unevidenced cleanup as unverified. Recorded ownership supports recovery. These are worker instructions. Orch adds no runtime reaper, registry, or parser or state-machine enforcement.

- The run's lifetime is the standard. Keep panes alive across turns while a `/goal` is in progress. Resume with `orch resume --run <id>`.
- On completion (success, failure, cancellation, or early exit), call `orch run end`. Tell the user the removal confirmation. Report any leftover worktree along with the reason.
- **Close only panes you spawned.** `orch` closes only pane IDs recorded in its run, and refuses another Head's run. Never close a user's pane or another session's pane.
- If a previous session crashed and its Head is gone, pick up that run with `orch resume --run <id>` to clean it up, or use `orch gc --orphans`.
- The final report states the mode, the keys used (including fallbacks and escalations, marked as e.g. "gemini-medium-m substitution"), confirmed defects and their resolution, remaining plausible risks, and unknowns.

## 8. Accounts

Pane workers default to `--account auto`: Codex/Claude use the resolved `cr codex` / `cr claude` executable when available, with fixed catalog model/effort and Codex inline-screen flags. CR selects and rotates accounts; inherited `CR_LAUNCH_EMAIL` is cleared and `CR_HOME` is preserved. Other providers or missing CR use native startup. Explicit `--account cr` requires CR and a supported provider. Explicit `same` (Head login) and `hook` retain native CLI startup. One-off `orch ask` / `orch do` default to `auto`: with a cr registry they pick an account through `ORCH_ACCOUNT_CMD` or the bundled `orch-account-cr` adapter and rotate once on an authentication failure; otherwise they use the Head login (`same`). CR startup keeps unfocused owned placement, detects the agent by pane, assigns its worker name, and checks registration, readiness and trust; failures close the owned pane. CR model fallback stays on CR for supported providers and skips legacy hook retries. For optional direct account selection, use `--account hook` with `ORCH_ACCOUNT_CMD`. An adapter for the cr registry ships with this skill at `scripts/orch-account-cr`; point `ORCH_ACCOUNT_CMD` at its absolute path (e.g. `~/.claude/skills/orch/scripts/orch-account-cr`) (it only reads the registry and aligns that account's home with global instructions, skill and hook links, and Codex hook trust state). With registry priority `custom`, the hook selects usable accounts by ascending nonzero rank (zero or missing ranks last), then email local part and full email, regardless of capacity mode. Other priorities retain the legacy headroom order: minimum of 5h and weekly remaining descending, then weekly remaining descending. For explicit hook workers, capacity fallback tries a different account with the same key first.

## 9. Layout (enforced by orch)

The Head takes the full-height left third; workers stack top to bottom at equal height in the right two-thirds column. Legacy spawns use `--no-focus`; Herdr.app spawns use space/tab labels without moving focus. Herdr.app rewrites the split document with version checks: Head weight 1, worker column weight 2, equal worker rows. Overflow tabs use full-width equal rows. Foreign terminal or mod blocks stop layout changes (I6). **Don't steal the user's focus:** Herdr's `pane zoom` and `agent prompt` move the UI to the target tab, so don't call them directly (orch doesn't either). If a tab has a user pane, spawn stops (it never moves or closes it). If the layout breaks, use `orch layout`. If you need a pane for a plain command rather than delegation, prefix the command with `ORCH_RAW_HERDR=1` to get past the hook. Help lookups (`herdr pane split --help`, `herdr-app do pane.split --help`) pass the hook without it. Raw app pane creation and `hc run -- <agent>` are guarded too.
