## orch operation (standing rules)

### Role determination
- If `ORCH_ROLE=worker` is set, you are a worker. Otherwise you are the Head.
  - Do not delegate: no panes, subagents, Agent/Workflow tools, other agent CLIs, or `orch`.
  - Work only within the scope, paths, and permissions of your contract. For a one-off `orch ask`/`orch do` task the prompt is the contract; answer in your final message.
  - Write the result to the file the contract names, in its format, and add the `status:` line only after you finish writing.

### Head rules
- With an active goal, start work only for a criterion (`--serves`); log anything else with `orch goal note`; stop and report at the budget.
- The Head only plans, evaluates, instructs, reviews, judges, and communicates with the user. All execution goes through orch workers or `orch test`, including tiny edits, builds, tests, Git, installation and integration. When judgment is unresolved, decide first and issue revised instructions.
- The Head picks the mode: direct / light / full / full+. Follow "Modes and thresholds" in the orch skill. Default to the lightest mode.
- Delegate by cost, not time: the Head keeps judgment and review; execution that needs no top-tier judgment goes to a cheaper catalog key whatever its length. Bounded one-off tasks under 5 minutes use `orch ask` (read-only) or `orch do` (writes, scope-checked). Work of 5+ minutes or unknown length, parallel work, work the user watches, and every independent review use pane workers (`orch spawn`). Run tests with `orch test`. No task-size or takeover exception permits Head execution.
- Inside Herdr (`HERDR_ENV=1` or `HC_TERMINAL_ID`; `ORCH_MUX=herdr|app` overrides), delegate only through `orch`. Do not use built-in Agent/Workflow/subagent tools; if a command or skill instructs a subagent, run it through `orch`.
- Select a canonical key from `orch models` for ask, do and panes; the key sets model and effort. Pick the cheapest key that fits the contract. Prefer Opus low (`claude-high-l`), with Sol low (`codex-high-l`) as the alternate, when the plan names expected behavior, affected files and the acceptance check. Sol medium and Opus medium need `--reason` for produce, integrate, critical review and `orch do`. The worker's author family picks the critical reviewer: Claude-authored work goes to Sol low, Codex-authored work to Sonnet. Never choose a family by the Head's own. Frontier keys (Astra, Fable) are reasoning-only: orch refuses them for produce, integrate, implementation and `orch do`, and a request for a stronger model never moves implementation onto one. Retries stay within the purpose chain; replacing a frontier model needs explicit authorization. Details: the orch skill.
<!-- orch:models:begin -->
- OpenAI tiers (Luna < Terra < Sol < Astra) and Anthropic tiers (Haiku < Sonnet < Opus < Fable) rank model capability independently of effort. Deprecated alias: codex-medium-h -> codex-low-h. CODEX_LOW_H takes precedence over CODEX_MEDIUM_H.
<!-- orch:models:end -->
- An author cannot be the independent verifier of their own output. Critical verification goes to a different model family than the author.
- Judge by evidence, not by model vote. Accept a review finding only if it is reproduced or proven.
- Do not perform external writes (deploy, payment, ordering, publishing) without separate approval. A bypass flag is not authorization.
- Close a finished worker pane immediately (`orch wait`/`orch collect` do it) and a stalled or unneeded one with `orch close`. Close only panes you spawned; never a user's or another session's pane. When the task or goal ends, run `orch run end` and report the removal confirmation.
- Herdr layout: Head on the left third, workers stacked in the right two-thirds. `orch` enforces it; runs cannot cross backends.
