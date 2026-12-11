# orch

`orch` is a multi-agent executor that runs on legacy Herdr and Herdr.app panes. The main session (the Head) hands subtasks to workers as contract files, then has a different model family verify the results.

The Head usually runs on the top-tier model, so orch delegates by cost, not time: the Head keeps judgment and review, and execution goes to cheaper catalog keys. One-off tasks skip panes entirely with `orch ask`/`orch do`; `orch test` keeps full test logs out of the Head's context.

- Setup guide: `docs/setup.md`
- Design doc: `skill/references/design.md`
- Decisions and changes made during implementation: `skill/references/decisions.md`
- Operating manual for the Head: `skill/SKILL.md` (skill name `orch`)

Detection: `ORCH_MUX=herdr|app` overrides `HERDR_ENV=1` (legacy), then `HC_TERMINAL_ID` (app). Herdr.app requires `hc`, a running hc server, and `herdr-app`; legacy requires `herdr`. Runs retain their backend. Both preserve focus and protect foreign panes.

## Four layers

| Layer | Location | Role |
|---|---|---|
| (1) Constitution | `constitution/orch-block.md` -> `~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.gemini/GEMINI.md` | Role determination (Head/worker) and standing rules |
| (2) Executor | `orch` (single Go binary) | Model catalog, pane lifecycle and layout, contract/result files, fallback, cleanup |
| (3) Hook | `orch hook claude\|codex\|agy` | Blocks re-delegation by workers and the Head's built-in subagents inside Herdr |
| (4) Playbooks | `playbooks/*.yaml` -> `~/.orch/playbooks` | Stages and lanes per task type |

## Install

Full guide (prerequisites, verification, accounts, update, rollback): [`docs/setup.md`](docs/setup.md).

```bash
make install     # check(vet, test, playbook check) -> link ~/.local/bin/orch -> orch install (backup, then install constitution/hook/skill/playbooks)
orch doctor
```

`orch install` first backs up any file it will change to `~/.orch/backups/<timestamp>/`. Install writes orch’s Codex hooks to `~/.codex/hooks.json` and automatically trusts them in `~/.codex/config.toml`. An inherited `CODEX_HOME` has no effect on these paths. If automatic trust fails, install reports the reason and directs you to `/hooks`.

## Start with direct or light

The Head plans, evaluates, instructs, reviews, judges and communicates. Execution goes through orch workers or orch test, including tiny edits, Git, builds and installation. Read-only inspection and run contract/acceptance/decision writing support judgment. **direct** means lightweight orchestration with ask/do/test. **light** adds an independent review pane.

## One-off tasks (no pane)

```bash
orch ask --model codex-low-h "list the implementations of Store and their call paths"     # read-only, answer capped at 2000 chars
orch do  --model codex-high-l --own 'parser/**' --test "go test ./parser/..." "handle empty input in Parse"
orch do  --model codex-high-l --own 'docs/**' --background "draft the changelog for v0.4"      # returns task-N at once
orch wait task-2                                                                             # same report when it finishes
orch test "<repo canonical affected check>"                                                  # no model: exit code, failing names, capped excerpt
```

`orch test` reuses a pass for the same command and cwd on an identical clean Git tree. Dirty trees and failed commands are never cached. Use `orch test --fresh "<repo canonical affected check>"` after an environment change; a successful fresh run updates the cache. Run the repository's canonical affected check once on the final tree.

`orch recall` keeps per-query summaries in `~/.orch/cache/recall/` (at most 8 queries, private to your user). A repeat query rescans only runs whose files changed and reuses repository roots while their directories and `.git` entries are unchanged. Files changed within the last second are always reread. If the cache is missing, corrupt, symlinked or unwritable, recall scans normally with the same results. `GIT_DIR`, `GIT_WORK_TREE` or `GIT_COMMON_DIR` turns off reuse of repository roots, as do linked worktrees, `.git` files, and repository configs with `core.worktree` or includes. Platforms other than macOS and Linux do not use the cache but still search normally.

Flags go before the text; a text that starts with `-` goes after `--` (`orch ask --model codex-low-h -- "-1 or 1?"`).

Successful `orch do`/`orch ask`/`orch test` text reports start with `done <task> <kind> key=<key> <seconds>s` (seconds to one decimal), adding `test=0`, `commit=<first 7 characters>`, and `files=<n> +<adds> -<deletions>` when present. The answer follows for ask/do; a successful `orch do` then adds the net unified diff (same range as the counts; binary files by name only) when added+deleted lines are at most 60 (`--diff-lines N` sets the threshold, 0 disables); then one `dir: <task dir>` line; successful tests have no answer section. Failures, scope violations, hints, and nonzero tests keep the full report. The full diff, answer, and logs stay in `~/.orch/runs/<id>/tasks/task-N/`. No `orch run new` is needed. Children run with `ORCH_ROLE=worker`, so they cannot delegate further. `--json` keeps its fields and adds `diff` when a successful report includes the net diff.

## Local statistics and review contracts

**Quota cooldown.** When `orch wait` or the reaper detects a provider quota screen, orch records the stop by CLI kind and account label in `quota.json` under `ORCH_HOME` (default `~/.orch`). Labels include `default`, `same`, and labels from account hooks. For `same` and `default` the identity also includes the profile directory the CLI uses (`CODEX_HOME` for Codex, `CLAUDE_CONFIG_DIR` for Claude), so a stop on one profile does not block another. Workers whose account label names no single login, and workers with no account label, are skipped, and each worker records at most one stop. Orch reads a reset hint from the quota line and the two lines after it, such as `in 2h 15m`, `in 140h37m24s` or `at 15:00`, or waits for `ORCH_QUOTA_COOLDOWN` (Go duration, default `3h`). Either way the cooldown lasts at most 24 hours. Set `ORCH_QUOTA_COOLDOWN=0` to disable recording and checking. During cooldown, `orch spawn` refuses a model whose CLI kind and account match the entry, before opening a pane: `<key> quota exhausted for <kind> account <label> (seen <date time>, until <date time>); next in <purpose> chain: <key2>; rerun with --model <key2> or pass --ignore-quota`. The named key is the next key in the purpose chain that spawn would accept (a key that needs `--reason` is skipped when none was given) and that is not itself in cooldown; without one the next-key clause is omitted. With hook-selected accounts (`--account hook` or `best`) a manual refusal does not resolve the next key's account, so it names that key without the cooldown check and adds `(account not checked)` after it. Pass `--ignore-quota` to bypass the cooldown for that spawn. Fallback respawns also bypass the check. The check runs where the worker launches: for `produce` and `integrate` that is after the worktree is created, so a profile directory given as a relative path is resolved inside the worktree. A refusal removes a worktree and branch that the same call created, never one that existed before. The removal is never forced; when something stays, the error names it: the worktree, a path that orch could not confirm as its own checkout, or a branch that may have been created. A new DAG pane node starts on the next key found the same way, with the candidate account checked in every account mode (so for hook-selected accounts it can differ from the key a manual refusal names), and records `quota cooldown: <node> starts on <key> instead of <key>`. Resumed nodes and nodes without such a key keep their original key. Collecting a `done` result from a worker of the same CLI kind and account that started after the quota stop was seen clears the entry. `orch ask` and `orch do` are unaffected.

`orch stats [--since <duration>] [--json]` reads local `runs/*/tasks/*/task.json` (ask/do/test) and `run.json` pane workers without changing files or triggering disk cleanup. The default window is `168h`. In the text table, statuses such as `working`, `closed`, and `running` contribute only to the total `n`. Rows are grouped by `kind`, `key`, and `purpose`. A pane worker with a recorded role and no purpose is grouped under `(<role>)`, for example `(produce)`. A pane worker with neither shows `-` in text and an empty `purpose` in JSON. Rows are sorted by kind and then by descending count. The text columns are `kind key purpose n done failed blocked partial quota other test_failures scope_violations retries fallbacks mean_seconds`. Text `failed` counts failed, timeout, and lost. `blocked` and `partial` each count their namesake status. `quota` counts quota and capacity. `other` counts content-blocked. JSON `failed` remains the sum of those five columns. JSON `statuses` counts every raw status and `fail_causes` counts recorded causes. The `fail_causes` field is omitted when no causes were recorded. When `orch collect` downgrades a finished worker to failed it records `fail_cause` (`scope-violation`, `scope-unchecked`, `commit-failed`; a recorded startup abort gets `start-failed`) and `fail_detail` on the worker and adds a downgraded event to the run record when the stored cause changes; pane `scope_violations` counts `scope-violation` causes, and older records without a cause count as 0. Missing values print `-` (JSON `null`); malformed records are counted in `skipped`. One-off fallbacks and pane test outcomes are not recorded and remain unknown. Means use only available completed durations: task `duration_ms`, or pane `closed - started`. Filtering uses record `started`, falling back to run `created` for older tasks without start timestamps; if run metadata is unavailable, tasks fall back to their task.json modification time. Heartbeat times are never used. This reports retained local evidence; pruning can remove older records. The `by Head family` section groups pane workers by Head family, worker family and catalog key. Older runs with no Head family appear as `unknown`. JSON exposes the same rows as `by_head`.

A `produce` or `recon` worker spawned without `--purpose`, whose role names no fallback chain, gets a default purpose: the first chain in a fixed order that contains its key. For `produce` the order is `mech-impl`, `impl`, `hard-impl`, `docs`, `alt`; for `recon` it is `explore`, `extract`, `analysis`, `web`, `synthesis`. A key in none of these chains, and every other role, keeps an empty purpose, and a default that would make a valid spawn invalid is dropped. Spawn then prints `orch: <name>: purpose defaulted to <purpose> (role <role>, key <key>)` on stderr. DAG pane nodes without a purpose follow the same rule. Such a worker now has a fallback chain for quota and capacity fallbacks, and stats groups it under that purpose instead of `(<role>)`. A pane failure measurement records the worker's `fail_cause` as its reason when one is set, `blocked` when the worker ended blocked, and `validation` otherwise. A worker that fails to start is recorded with reason `start-failed`. A failed `orch test` task records `test-exit` for a non-zero exit and `test-timeout` for a timeout; a test command that could not start keeps `exit`. Other task reasons are unchanged. `orch measure report` adds a `failure_reasons` object with the count of failure events per reason; older records keep the reason they were written with, such as `exit` or `validation`. In `orch stats`, a failed pane worker with no recorded cause whose result file says `status: done` is counted in `fail_causes` as `downgraded-unrecorded`. This class is decided when stats reads the records: stats opens result files read-only, and a missing or unreadable result file leaves the worker without a cause. Stats never rewrites a run, task or measurement record. See [operations](docs/operations.md) for the units of the task `--timeout` flag and for which commits the scope check counts.

The Head table (`head` in JSON) reads `measurements/head_sessions.jsonl`: sessions, requests, median/max context, delegations, inspection Bash calls and requests per delegation for sessions with delegation. Per session the row with the latest last timestamp wins (then most requests, then the later append); filtering uses that timestamp. Missing context and ratios remain unknown. Malformed summary lines are skipped and counted (`skipped`); if the file cannot be read, task and pane rows still print and the Head section shows `head: unavailable (<reason>)` (`head_error` in JSON). Claude Stop updates these content-free summaries independently of usage-record collection; local synthetic placeholders are excluded. Only sessions with at least one orch call (delegation, wait or other `orch` phrase) enter the table; the rest are counted as `non_orch_sessions`. Each row also stores `last_context` (inclusive input of the last request) and the character counts of tool results by source (`result_chars_read`, `_inspect`, `_orch`, `_other`); only lengths are stored, never the content. The text shows these as one `context share:` line of percentages. When a Head session's `last_context` reaches `ORCH_HEAD_CONTEXT_WARN` (default 250000, `0` turns it off), the next prompt gets a one-time note to record state and compact or resume in a fresh session.

`orch report [--run ID | --for-terminal T] [--json | --html [--open]] [--full]` builds a concise run report from the run directory with no model call. Run choice: `--run`, else the active run whose Head pane is `T`, else that pane's latest closed run, else the latest non-ad-hoc run with workers or tasks (none: exit 1, `orch report: no run found`). By default it writes `<run>/report.md` and prints the path; `--json` prints the cockpit contract (run, kpi, acceptance, timeline, by_key, markdown) to stdout; `--html` writes `<run>/report.html` (conclusion, three KPI tiles and the final blocks only, one page and two at most; without final.md a notice, the KPIs and one timeline chart; `--full` appends the run record: request, acceptance criteria, Head decisions, task table, findings, events; deepeet design-system monochrome, light/dark, A4 print, two inline SVG charts, no external requests; all run text is escaped) and `--open` opens it on macOS. `--json` and `--html` cannot be combined. The cockpit Report view calls `orch report --for-terminal T --json`. Before `orch run end`, the Head writes its final report to `<run>/final.md` (`# title`, then `## 결론`, `## 한 일`, `## 검증`, `## 남은 위험` with `[높음|중간|낮음]` marks, `## 확인할 것` with `- [ ]` items); `--json` returns it as the top-level `final` field, `--html` and the default `report.md` show it alone (the automatic run record is added only with `--full`), and `orch run end` writes the concise `report.html` and warns on stderr when a non-direct run has no final.md or final.md is over 80 lines.

```bash
orch stats --since 336h
orch contract new crit --role verify-critical --model claude-medium-m --reviews impl --diff HEAD~1..HEAD --mech task-4 --focus "empty input" --run RUN_ID
```

`--reviews` generates a filled, read-only review contract and saves the nonempty diff as `evidence/<name>.diff`. `--cwd` selects the repository; otherwise the reviewed worker's recorded worktree, then cwd, then the current directory is used. `--mech` accepts a task id (resolved to this run's `tasks/<id>/test.log`) or an existing file path. Critical reviews require severity-sorted defects with file:line and repro evidence (top 10); neutral reviews embed the acceptance checklist; adversarial reviews require `--focus` and seek a refutation or counterexample. Focus text is included in every role's plan. Without `--reviews`, the existing editable template is unchanged.

## Advanced operations

See [advanced procedures](skill/references/advanced.md) for full/full+, DAG, accounts and layout; [measurement, eval, uninstall and guard boundaries](docs/operations.md) for local evidence and safe removal. Savings have not been demonstrated.

Claude Stop can collect Head usage automatically with phase `session`; `ORCH_AUTO_MEASURE=0` opts out and `~/.orch/measure.log` records errors. See [Automatic Head collection](docs/operations.md#automatic-head-collection) for installation and partial-coverage limits.

## Automatic updates

`orch update [--dry-run] [--quiet] [--models]` fast-forwards the registered checkouts from origin and reruns their install commands. It skips dirty checkouts, non-default branches, checkouts with a live orch writer, and local commits not on origin, and retries an install that failed. `orch models refresh` commits and pushes model id changes from a temporary worktree, never from your checkout. Any orch command starts it in the background once every 6 hours (`ORCH_AUTO_UPDATE=0` turns this off), and on macOS `orch install` schedules it daily at 03:00 through launchd. See [Automatic updates](docs/setup.md#automatic-updates).

## Disk retention

`orch gc [--orphans] [--disk]` also prunes old disk data. Use `orch gc --disk` for disk cleanup alone without pane access; `--disk` and `--orphans` cannot be combined. Head invocations automatically launch detached disk cleanup at most once per 24 hours, with output in `~/.orch/prune.log`.

Before applying retention, disk GC sweeps recorded automatic worktrees from closed runs. It defers when a pane may still exist or a task writer is live or unverified, and reports why each worktree was retained. Explicit worktrees and existing user checkouts are outside the disk sweep.

`orch run end` recognizes merged work from Git ancestry even when the run record is stale. Cleanup after run end, GC, or `orch merge` requires the source HEAD to be attached to a branch. It verifies the linked checkout, its recorded branch, and that its current HEAD is an ancestor of the source checkout’s HEAD. If the worktree directory is already missing, cleanup still checks the recorded branch’s ancestry and can remove its matching stale Git registration. Dirty or untracked files, unknown ignored content such as `.env`, and changed, foreign, or symlinked checkout paths are retained. Only these ignored directories at the worktree root may be discarded with an otherwise clean worktree: `node_modules`, `.next`, `.nuxt`, `.svelte-kit`, `.turbo`, `.cache`, `.build`, `build`, `dist`, `target`, and `__pycache__`. Same-name files and symlinks are retained. A nested `.env`, `.env.*`, or `.git` entry also preserves the worktree. Cleanup checks those directories without following symlinks and uses Git’s normal worktree removal.

`ORCH_RETENTION_DAYS` sets the retention window in whole days (default 7; invalid values use 7; 0 disables disk pruning). `ORCH_AUTO_PRUNE=0` disables only the automatic trigger. Old closed runs and ended goals retain metadata, Markdown at every depth, task records and lock files; heavy evidence and scratch data are removed. Old ad-hoc runs are deleted entirely. Active or recently updated runs/goals, runs holding worktrees or unfinished/live tasks, and ended goals referenced by non-closed runs are protected. Runs linked to a goal are compacted only when that goal is ended or missing. Compaction markers prevent repeat walks until new activity occurs.

Old `tests/*.log`, `codex-goal-cache/*.json` and `cache/ask/*.json` files are removed; ask entries retain at least their configured cache TTL. Symlinks are never followed during cleanup. Measurements, backups, locks and hook-debug logs are outside this policy. Workers should keep toolchains, virtualenvs, package/module caches and build outputs in a task-specific directory under `$TMPDIR` outside both the checkout and `~/.orch`, with only small logs or excerpts under `evidence/`. Before finishing, workers should remove known disposable artifacts they created in the checkout and in their task-specific temp directory. Preserve foreign, shared, and unknown paths, and report any generated artifacts left behind.

Workers use fresh run/task-scoped resource identifiers and preserve existing user or shared identifiers. They record exact IDs or paths, endpoint/context, and ownership immediately after each creation in an authorized manifest or existing captured logs. Before every stop or deletion, they verify the endpoint/context and ownership against that record and use explicit recorded builder identifiers and cache paths. Enable container auto-remove only after inspecting the exact immutable image ID and effective runtime mounts and proving no volume can be removed, including anonymous volumes from image `VOLUME` declarations. Launch using that exact inspected ID. If proof is missing or launch would use a mutable tag or a newly pulled different image, leave auto-remove disabled and use manual exact-ID container removal without volume-deletion options. Verify absence even after auto-remove. Record image IDs before building. Delete by exact ID only when evidence shows the task newly introduced the image, no container references it, it has no shared or other tags, and it is outside the requested deliverables. Preserve preexisting, deduplicated, or unknown images and tags whose removal could delete them. Preserve requested deliverable files and images, preexisting or shared services, resources of unknown ownership, all volumes and bind data. Resource-creating verification requires existing permission to create and clean up resources. The one-off evidence path is for reference only. Cleanup of other disposable resources is best effort.

Workers must personally clean up every container they start on a local engine or VM, including containers started through tests, Compose, or dedicated builders and containers requested as deliverables. When task use ends, gracefully stop and remove them by exact ID without force or volume deletion. Before reporting success, verify their absence with a successful query that includes stopped containers on the same local runtime and endpoint/context. Runtime errors and unreachable runtimes leave absence unverified. This policy grants no remote cleanup rights.

Normal and review results and compact ask/do replies report the local container outcome in Artifact cleanup as `none`, `removed-verified`, `blocked`, or `unverified`. If any container remains or absence is unverified, report blocked or partial with the IDs, context, and reason. Withhold `status: done` and any success summary. Timeout or SIGKILL can prevent cleanup and reporting, and local containers can survive CLI exit. Treat interrupted execution as unsuccessful and unevidenced cleanup as unverified. Workers are responsible for this policy. Orch adds no runtime reaper, registry, or parser or state-machine enforcement.

## Model catalog

`orch models` shows the full list. `orch models --json` emits the resolved catalog as objects with `key`, `kind`, `family`, `tier`, `model`, `effort`, and `display` fields. The Head picks by key only; `orch` assembles the CLI arguments.

<!-- orch:models:begin -->
| Key | CLI | Family | Tier | Default model | Effort | Model variable |
|---|---|---|---|---|---|---|
| `codex-low-h` | codex | openai | Luna | `gpt-6-luna` | high | `CODEX_LOW_H` |
| `codex-medium-m` | codex | openai | Terra | `gpt-6.1-terra` | medium | `CODEX_MEDIUM_M` |
| `codex-high-l` | codex | openai | Sol | `gpt-6.2-sol` | low | `CODEX_HIGH_L` |
| `codex-high-m` | codex | openai | Sol | `gpt-6.2-sol` | medium | `CODEX_HIGH_M` |
| `codex-top-h` | codex | openai | Astra | `gpt-6.2-astra` | high | `CODEX_TOP_H` |
| `codex-top-m` | codex | openai | Astra | `gpt-6.2-astra` | medium | `CODEX_TOP_M` |
| `claude-low-h` | claude | anthropic | Haiku | `haiku-5.5-high` | high | `CLAUDE_LOW_H` |
| `claude-low-m` | claude | anthropic | Haiku | `haiku-5.5-medium` | medium | `CLAUDE_LOW_M` |
| `claude-medium-m` | claude | anthropic | Sonnet | `sonnet-5.5-medium` | medium | `CLAUDE_MEDIUM_M` |
| `claude-high-l` | claude | anthropic | Opus | `opus-5.5-low` | low | `CLAUDE_HIGH_L` |
| `claude-high-m` | claude | anthropic | Opus | `opus-5.5-medium` | medium | `CLAUDE_HIGH_M` |
| `claude-top-h` | claude | anthropic | Fable | `fable-5.2-high` | high | `CLAUDE_TOP_H` |
| `claude-top-m` | claude | anthropic | Fable | `fable-5.2-medium` | medium | `CLAUDE_TOP_M` |
| `gemini-medium-m` | agy | google | Gemini | `gemini-3.8-flash-medium` | — | `GEMINI_MEDIUM_M` |

OpenAI tiers (Luna < Terra < Sol < Astra) and Anthropic tiers (Haiku < Sonnet < Opus < Fable) rank model capability independently of effort. Deprecated alias: codex-medium-h -> codex-low-h. CODEX_LOW_H takes precedence over CODEX_MEDIUM_H.

Defaults are generated from `models.yaml`. Override shared model ids in `~/.orch/models.yaml` (or `ORCH_MODELS_FILE`), for example `models: {sol: new-model-id}` updates both Sol keys. An overlay may also set per-key effort with `keys: [{key: codex-high-l, effort: low}]`; other fields are rejected. Per-key environment variables override overlay model ids. `orch models` shows resolved ids and their source.
<!-- orch:models:end -->

Choose Luna or Haiku high (`claude-low-h`) for qualified lookup and extraction. Choose Terra or Sonnet for qualified scoped fixes and writing. The cost gate starts at Sol and Opus. Prefer Opus low (`claude-high-l`), with Sol low (`codex-high-l`) as the alternate, when the plan specifies expected behavior, affected interfaces or files, and the acceptance check. This preference holds whatever the Head vendor; the worker's actual author family picks the critical reviewer: Claude-authored work gets Sol low (`codex-high-l`), or Sol medium (`codex-high-m`) for a named deeper review, and Codex-authored work gets Sonnet (`claude-medium-m`), or Opus medium (`claude-high-m`) for a named deeper review. Use qualified Terra or Sonnet for narrow fixes. Return plan gaps to the Head and select higher effort only for a named unresolved reasoning need. Sol medium (`codex-high-m`) and Opus medium (`claude-high-m`) need `--reason` naming the reasoning the plan cannot settle when they produce, integrate, critically review or run `orch do`; orch refuses them without it. Choose the family by what the contract needs, never by the Head's own family; orch records the Head family and warns when every producer in a run shares it. Diagnose a first ordinary test failure at the selected effort. Select Astra or Fable explicitly when the contract warrants a frontier model. Frontier keys are reasoning-only (design, analysis, review): orch refuses them for produce and integrate roles, implementation purposes and `orch do`. A user request for a stronger model applies to those reasoning lanes and never moves implementation onto a frontier key. Use medium (`codex-top-m` or `claude-top-m`) for bounded reasoning and high (`codex-top-h` or `claude-top-h`) for substantial ambiguity or deep reasoning. Gemini remains the independent neutral-review default. Direct `orch ask` and `orch do` keep their selected key. After account or session recovery, pane and inline DAG fallback can select an eligible purpose-chain peer for confirmed provider exhaustion. Replacing a frontier model requires an explicitly authorized key.

## Development

```bash
make check       # go vet, go test, playbook schema check
git config core.hooksPath .githooks
```

The pre-commit hook runs `gofmt -l`, `go build ./...` and `go vet ./...` when Go files are staged; it does not run tests.

Commits use an English `type: imperative summary` subject of at most 72 characters. The local hook enforces the format. Allowed types: `feat`, `fix`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`, `perf`, `security`, `revert`.

## Goals

Codex 0.162 skips UserPromptSubmit for the native `/goal <objective>` command. Its PreToolUse guard reads goal events from the rollout transcript and blocks the first tool call until an orch goal is frozen for the Head pane; a draft does not suffice. During compilation its goal-specific rule permits orch goal/help/models/status commands and edits under ORCH_HOME; the managed Head execution guard independently restricts direct edits to run contracts/dag.yaml/acceptance/decisions/findings and the current Head's newest draft goal.md. The `codex-prompt` hook still covers plain prompts that start with `/goal` text. Claude transcripts have no such goal events and are unaffected.

Long `/goal` sessions can use a frozen criteria list and a budget. Start with `orch goal new --text "<goal verbatim>"`, fill `goal.md` with 1–8 numbered criteria and a `- check: CMD` for each, non-goals, absolute Scope globs, and hours/max-workers/fix-rounds budgets. Then run `orch goal freeze`.

Every spawn/do needs `--serves N[,M]`; fixes use `--fix-of SHARD` (or spawn names `fix-api` / `fix2-api`) and default to two rounds per shard. New runs link automatically to the active goal of the Head pane. Discoveries outside the list go to `orch goal note "..."`, not more work. Inspect progress with `orch goal status` and finish with `orch goal check`: exit 0 means met, 1 checks failed, 2 bad file/no active goal, 3 budget stopped, and 4 criteria tampered. At the budget stop, report results and backlog and ask the user before `orch goal extend --hours N --max-workers N --reason "user: ..."`. `orch goal end` prints the backlog.

Claude and Codex prompt hooks provide goal setup context for matching prompts and restrict Claude edit tools and Codex `apply_patch` edits (including shell heredoc patches) to the goal's Scope, allowing orch/Claude configuration and temporary files. The managed Head execution guard additionally redirects recognized execution and direct edits; its precise coverage is documented in [operations](docs/operations.md). agy has no prompt hook. See the skill's Goals section for the full file format and flow.
