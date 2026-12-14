# Worker contract (v1)

Every station's reply must be a JSON object that matches a schema in
[`schemas/`](../schemas). The agent may wrap it in prose or a ```json fence:
wonder takes the whole reply if it is JSON, then the last fenced block, then
the last balanced `{…}`.

If the reply doesn't validate, wonder retries once with the validation error
appended to the prompt. A second failure fails the station.

| station | schema |
|---|---|
| spec | [`spec.v1.json`](../schemas/spec.v1.json): `goal`, `acceptance_criteria[]`, `assumptions[]`, `risk` (low/medium/high), `files_likely_touched[]`, optional `questions[{question, suggested}]` (max 5) |
| build, fix | [`worker.v1.json`](../schemas/worker.v1.json): see below |
| review | [`review.v1.json`](../schemas/review.v1.json): `verdict` (approve/changes), `findings[{severity, area, issue}]`, `summary` |
| replay judge | [`judge.v1.json`](../schemas/judge.v1.json): `missed` (bool), `reason` |

## Questions up front

The spec may return `questions`, each with a `suggested` answer. wonder writes
every spec in the batch first, asks all the questions at once, and records each
answer in the spec (`answer`, plus `answered_by`: `you`, or `suggested` when
nobody was asked because of `--yes` or no terminal). Later stations get the
spec with the answers in it. Questions left open park the run as
`waiting_answers`; `wonder resume` asks them again.

Write stations (build and fix) share this contract:

```json
{"status": "done|blocked|failed", "summary": "str", "files_changed": ["str"], "notes": "str"}
```

- `done`: wonder commits the worktree and pushes.
- `blocked`: the run stops with status `blocked` and shows `notes` to the human.
  wonder never answers an agent's question for you. Run `wonder resume <issue>`
  after you sort it out (for example, by editing the issue).
- `failed`: the run fails, and `wonder resume` retries the station.

Breaking changes to a schema add a new `vN` file and bump the version.

## Isolation

Workers mix the chocolate; wonder holds the shipping keys. In every station,
both subprocesses and herdr pane commands start with `GH_TOKEN`, `GITHUB_TOKEN`,
`GH_ENTERPRISE_TOKEN` and `GITHUB_ENTERPRISE_TOKEN` unset. wonder's own `gh`
commands keep the user's credentials.

Only Copilot keeps `COPILOT_GITHUB_TOKEN`, which it can use to authenticate
itself; Claude and Codex lose that too. For Copilot, use its saved login or
`COPILOT_GITHUB_TOKEN`; general GitHub token variables are stripped even if
you previously used them for Copilot authentication.

- Claude build/fix enables [Bash sandboxing](https://code.claude.com/docs/en/settings-reference#sandbox)
  with filesystem isolation, no unsandboxed retry, and failure if the sandbox
  is unavailable. Shell writes stay in the worktree and the CLI's scratch/cache
  paths by default; shell reads of `~/.config/gh` are denied, and so is all
  network (`strictAllowlist`, matching Codex). A matching Read deny rule protects
  file tools too. The git/gh/`security` command deny-list stays on, but the
  macOS Keychain itself is not sandboxed.
- Codex build/fix keeps `-s workspace-write`, whose shell network access is
  [off by default](https://learn.chatgpt.com/docs/agent-approvals-security#network-access).
  wonder supplies no network override. Read stations use `-s read-only`.
- Copilot keeps its git/gh tool denies and disables built-in MCP servers;
  read stations also deny shell and write tools.

The walls also stop most toolchains from writing their caches (Go's build
cache, npm, cargo) or fetching dependencies, so workers often can't build or
test. That is deliberate: CI on the PR is the test run, and a red build goes
back to the fixer.

These are CLI guardrails, not a separate user account or container. Most host
files remain readable. Copilot's authentication token remains accessible to
its shell, and its stored credentials (including gh login fallback) are not
isolated. CLI settings, extra station `args`, hooks and external tools can
widen access; keep them trusted. In particular, Codex config can enable shell
network access, and Claude settings can add writable paths or exclude commands
from its sandbox. Other credential stores are not comprehensively hidden.

## Usage limits

When a CLI exits with a usage-limit error, the run becomes `paused_rate_limit`,
with the reset time if the CLI gave one. No new stations start in that process.
`wonder resume` continues from there. wonder never retries in a loop.
