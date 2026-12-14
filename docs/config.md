# wonder.toml (format v1)

`wonder init` writes this file at the repo root, using only the agent CLIs it
finds on your PATH. Unknown keys are an error, so typos don't pass silently.

```toml
[factory]
max_panes = 3            # max workers running at once, across all issues
base_branch = "main"
max_cost_usd = 0         # per-run priced spend cap; >= 0, 0 = no cap

[router]
allow_auto = false       # true: PRs that pass every rule merge without the gate
max_diff_lines = 400

[stations.spec]
worker = "claude"        # claude | codex | copilot
model = "sonnet"         # optional; omitted = the CLI's own default
prompt = ".wonder/prompts/spec.md"

[stations.build]
worker = "codex"
prompt = ".wonder/prompts/build.md"
# args = ["-c", "model_reasoning_effort=high"]   # extra CLI args, any station

[stations.fix]
worker = "codex"
prompt = ".wonder/prompts/fix.md"
max_attempts = 3         # CI fix attempts before the run fails

[stations.review]
prompt = ".wonder/prompts/review.md"

[[stations.review.workers]]
worker = "codex"

[[stations.review.workers]]
worker = "claude"
model = "opus"

[eval]
runs = 3                 # replay runs per prompt per example

[eval.judge]             # the LLM judge that scores misses during replay
worker = "claude"
model = "sonnet"
prompt = ".wonder/prompts/judges/miss.md"
```

## Cost

wonder records tokens, dollars and agent time for every call (see
`wonder status`, the golden-ticket card and `wonder stats`). Claude Code reports
its cost itself, at API prices, also on a subscription where nothing is billed
per call. Codex and Copilot report tokens only (Copilot bills premium requests,
not tokens); to see dollars for them, add your prices
(USD per million tokens) — wonder ships none, because prices change:

```toml
[pricing.codex]
input = 1.25
cached_input = 0.125
output = 10.0
```

Without it, their calls show as "unpriced tokens". `[pricing.copilot]` works the
same way.

Set `[factory] max_cost_usd` to put a lid on each run's spend. It defaults to
`0` (no cap) and must be >= 0. Only priced dollars count: Claude's reported cost
and tokens priced with `[pricing.*]`. Unpriced tokens don't count toward the cap.

After each agent call, including JSON retries, spending above the allowance
parks the run as `blocked`. `wonder status` shows a note such as
`budget: spent $2.10 of $2.00 cap`. The call that crossed the cap and parallel
reviewers already in flight may finish; wonder stops before the next call.
Completed work and usage are saved.

`wonder resume <issue>` gives a budget-blocked run one more `max_cost_usd` of
allowance and continues it. The cumulative allowance is saved in run state,
so restarting doesn't refill the chocolate pot. Overspend still counts: a
$2.00 cap becomes $4.00 on resume, regardless of how much the last call spent.
`wonder run` and `wonder pick` don't grant extra allowance. This cap applies to
issue runs; tasting-room replays have their own usage totals.

Prompt paths are relative to the repo root. If a prompt file is missing, wonder
falls back to the built-in default with the same name.

## Router rules

A PR goes to the human gate if any of these hold:

- any reviewer says `changes`
- the diff is longer than `max_diff_lines` (added + deleted)
- a test file was deleted, or lost more lines than it gained
- the spec's risk is `high`

Otherwise it auto-merges, but only when `allow_auto = true`. The default is to
always ask.
