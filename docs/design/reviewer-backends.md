# A second reviewer backend: what the candidates actually do

Design record for
[issue 42](https://github.com/SnapdragonPartners/counterpoint/issues/42).

Status: Proposed (Claude, 2026-09-21; revised 2026-12-23 after review)

## Problem

Counterpoint reviews only with Codex. Issue 42 gives two motivations, in the
author's stated order: **availability**, because `appserver.DefaultCommand =
"codex"` makes Codex a hard dependency, and **lineage diversity**, because
Claude is the primary author in the intended workflow and a reviewer sharing
the author's training lineage shares its blind spots.

The issue proposed Google Antigravity (`agy`) as the candidate, with Gemini
CLI as the same-lineage fallback, and required a spike first because one
unknown — whether `agy` can be configured per invocation — could force a
redesign. This record is the result of that spike. Both candidates are
closed on the paths tested, for unrelated reasons, and the issue's premise needs restating
before any backend work begins.

## Method

Spiked on 2026-09-21 against software installed that day:

- **Antigravity CLI 1.2.7**, Homebrew cask `antigravity-cli`, driven only
  through `agy -p` headless mode. Roughly ten live turns, all on
  `gemini-3.8-flash-low` and `gemini-3.8-flash-high`, against a throwaway
  two-file Go repository in a scratch directory.
- **Gemini CLI 0.60.0**, npm `@google/gemini-cli`. No live turns: it could
  not authenticate.

Claims below are from the installed binaries, their bundled documentation,
and observed runs, not from the vendors' web documentation, which was wrong
on at least two points recorded here. Where a claim rests on a single
observation it says so.

## Antigravity CLI: closed on the security posture

### The blocking finding

**In every review-shaped run, an auto-denied tool call ended the turn with no
output at all.** `agy` printed the mechanism itself on stderr:

```
jetski: no output produced — a tool required the "read_file" permission that
headless mode cannot prompt for, so it was auto-denied.
```

That was four runs; other denial paths were not tested. The terminal envelope still
reports `"status":"SUCCESS"` with `"response":""`, so the failure is
invisible to a caller that trusts the status field.

The consequence is that no tested configuration was both restricted and
reliable. A turn that happens to use only permitted tools meets no denial and
could complete, so this does not prove that a productive read-only
configuration is impossible. But the reviewer chooses its tools, the spike's
agent reached for denied ones unprompted (below), and in the observed runs
that discarded the whole review after it had been paid for. The alternative that removes
the denials, `--dangerously-skip-permissions`, leaves shell, network,
delegation and whole-filesystem reads all live. Counterpoint cannot rest a
read-only review on the reviewer never asking for something it may not have.

### Why the review text cannot be recovered

`result.response` is the only text channel. The `agent_response`
`step_update` events carry `duration_seconds` and `usage` and **no text
field at all**, so the approach `internal/appserver/client.go` uses for
Codex — collecting streamed deltas and completed messages when the
structured result is absent — has nothing to collect. Verified by parsing
every event of a 168-event run: no `step_update` carried a string field
longer than 40 characters.

### Configuration cannot be scoped to Counterpoint

The spike's first unknown. Every route tried is closed:

| Route | Result |
| --- | --- |
| A settings-path flag | None exists. `agy --help` has no `--settings` or config-path option. |
| `ANTIGRAVITY_EXECUTABLE_DATA_DIR` | Ignored. `appDataDir` stayed `~/.gemini/antigravity-cli`. |
| Workspace `.agents/hooks.json` | Not discovered: `hooks_manager.go:53] loaded 0 named hooks from 0 hooks.json file(s)`, with the file at the repository root and cwd inside it. |
| Global `~/.gemini/config/hooks.json` | Discovered (`loaded 1 named hooks from 1 hooks.json file(s)`) — but it is the user's own configuration, and it is machine-global. |
| Redirected `HOME` | Breaks authentication, even with the credential files symlinked into the fake home. |

So Counterpoint cannot configure `agy` without writing into `~/.gemini`,
which mutates configuration that is the user's, not ours, and applies to
their own interactive sessions as well as ours.

### A `PreToolUse` hook did not grant permission

The bundled `agy-customizations` skill documents `decision: "allow"` as
"Automatically allow the tool execution". **It did not hold for the command
tested in headless mode.** A hook installed in `~/.gemini/config/` fired with
`toolCall.name` of `run_command`, the hook script returns
`{"decision":"allow"}` for that exact payload when the captured payload is
replayed through it, and the call was still refused with `permission check
failed for unsandboxed "go version"`. For that call the built-in permission
check ran regardless of the hook's decision.

In that test a hook could tighten and not grant. Other tools and permission
paths were not tested, so this does not prove that no build-capable
configuration exists. It does mean the documented route to one failed on the
kind of command a build review consists of, which is enough not to adopt it.

Two further limits on hooks, both observed:

- `workspacePaths` in the hook payload is `[]`, so a hook cannot tell a
  Counterpoint checkout from the user's own work and cannot scope itself by
  path. The process environment *does* reach the hook, so an environment
  marker set by Counterpoint would scope it — but that only helps a
  mechanism that can tighten, and tightening is not what a build review needs.
- Hook denials do not appear in `result.denied_actions`. A run whose hook
  denied five distinct tools reported `denied_actions: None`. Only the
  built-in permission check populates that field, so a hook buys no audit
  trail.

### The reviewer reaches well past the repository

On a plain "review `calc.go` for correctness defects" prompt against a
two-file repository, the agent attempted, unprompted:

`run_command`, `write_to_file`, `search_web`, `read_url_content`,
`invoke_subagent`, and `view_file` of **`/Users/dratner/.zsh_history`**.

The read of the user's shell history was stopped only by `agy`'s own
built-in check on reads outside the workspace — a hook allowing `view_file`
by tool name allows it. This is ADR 0001's sandboxed-reviewer adversary
behaving exactly as the ADR anticipates, observed without anyone trying to
provoke it. It is one observation, on one model, and it is not evidence of
intent; it is evidence that tool-name gating is not a control, because any
adequate hook would have to validate the path argument of every read and so
would be reimplementing a sandbox in shell.

Two related defaults compound it: the CLI advertises the whole product's
tool surface in its `init` event, including `browser_*`, `generate_image`,
`manage_inbox`, `schedule` and the subagent tools; and `run_command` runs
with `Cwd` set to `~/.gemini/antigravity-cli/scratch`, not the repository,
so a build-capable review would not even be running in the checkout.

### Where issue 42 was wrong in Antigravity's favour

Recorded so the next author does not rediscover them:

- **There is startup metadata.** The issue lists the absence of any policy
  echo as an accepted degradation. The `init` event reports
  `permission_mode`, `cwd`, `model` and the full tool list. That is useful
  for diagnosis and is not equivalent to what Counterpoint verifies for
  Codex: `threadFromResponse` and `checkSandbox`
  (`internal/appserver/client.go`) refuse a session unless the effective
  working directory, approval policy, network access, sandbox type and, for
  a build review, writable roots are what was requested. A mode label is not
  proof of confinement.
- **The bounded decline works.** Denied tools return a `TOOL_ERROR` telling
  the model not to work around the denial, the run continues, and the exit
  code is 0. Nothing hangs, so the durable invariant that every approval
  request gets an explicit bounded response is satisfiable. It is the
  *empty output* that makes this useless, not the decline itself.

### Where it was wrong against Antigravity, or simply out of date

- `--print-timeout` defaults to **`0s`, meaning wait until the turn
  completes**, not the 5m the issue and the vendor documentation both state.
  The hazard is unboundedness, not a low ceiling.
- Effort is baked into the model id (`gemini-3.8-flash-high`) as well as
  exposed via `--effort low|medium|high`. The `xhigh` gap against Codex is
  real.
- `agy models` serves `claude-sonnet-4-6`, `claude-opus-4-6-thinking` and
  `gpt-oss-120b-medium` from the same binary, so `--model` must pin a Gemini
  model explicitly or the reviewer may share the author's lineage after all.
- Usage fields are `input_tokens`, `output_tokens`, `thinking_tokens`,
  `cache_read_tokens`, `total_tokens`, reported per step and cumulatively.
  **There is no cache-write counter**, so `state.UsageBreakdown.CacheWrite`
  has no analogue and the usage ledger would need a per-backend capability
  note.
- `write_to_file` twice reported `state: DONE` while creating no file
  anywhere on disk. `DONE` is not evidence of effect.

### An instruction channel Counterpoint does not control

`agy` loads `AGENTS.md` and `GEMINI.md` from the **working tree**, walking up
from cwd to the repository root, as always-on rules, subject to its own
24 KB per-file cap and 20,000-token budget. That bypasses
`gitrepo.ReadInstructions`, which reads `COUNTERPOINT.md` **at the reviewed
commit**, bounds it, and quotes it into the prompt where it is visible in the
audit log. On this repository it would silently feed the reviewer `CLAUDE.md`
through the tracked `AGENTS.md` symlink. Any backend that auto-discovers
instruction files needs this addressed rather than noted.

## Gemini CLI: closed on the tested authentication path

Gemini CLI is the issue's named same-lineage fallback. It cannot sign in:

```
Failed to sign in. Message: This client is no longer supported for Gemini
Code Assist for individuals. To continue using Gemini, please migrate to the
Antigravity suite of products: https://antigravity.google
```

The Homebrew formula is already deprecated — "not supported upstream",
disabled 2026-12-18 — naming `antigravity-cli` as its replacement. npm still
publishes actively (0.60.0 latest, a nightly the same day), and an AI Studio
`GEMINI_API_KEY` would likely still authenticate, since the failure is
specific to the Code Assist OAuth path. Building Counterpoint's second
backend on a CLI whose vendor has just closed its primary auth path is a bad
bet regardless, so this was not pursued.

**This is worth recording anyway, because its design is what Antigravity's
should have been**, and it is the specification to measure future candidates
against:

- `--policy` and `--admin-policy` take policy files or directories **per
  invocation**. Read from the shipped bundle rather than the documentation:
  `getPolicyDirectories` resolves
  `...policyPaths && policyPaths.length > 0 ? policyPaths :
  [Storage.getUserPoliciesDir()]`, so supplied policy paths **replace** the
  user's policy directory rather than adding to it. Counterpoint could own an
  entire tier per run and exclude the user's own policies, touching nothing
  of theirs.
- A global `deny` rule excludes the tool **from the model's memory
  entirely**, so the model never sees `run_shell_command` or the web tools as
  options. Prevention at the root rather than interception after the fact.
- The shipped `non-interactive.toml` denies `ask_user` at priority 999, and
  `ask_user` in non-interactive mode is treated as `deny`. The bounded
  decline is a property of the shipped policy.
- `--approval-mode plan` is a per-invocation read-only mode, and
  `--session-id` lets the caller *supply* the continuity token rather than
  store a server-assigned one, which is simpler than either Codex's
  `thread_id` or Antigravity's `conversation_id`.

Two caveats found before the auth failure: the bundled `read-only.toml`
allows `google_web_search`, so a read-only posture must deny it explicitly;
and a workspace-trust mechanism silently overrode `--approval-mode`
("Approval mode overridden to \"default\" because the current folder is not
trusted"), so `--skip-trust` would be needed to make the posture
deterministic.

## What this does to issue 42

The issue's opening case — "a client who has Claude and Gemini but not Codex
cannot use it at all" — **is not served by either CLI as tested**. Google has
migrated individual Code Assist accounts off Gemini CLI and onto Antigravity,
and no tested Antigravity configuration met Counterpoint's threat model. This
closes two vendor CLIs on the paths tested, not the Gemini lineage: Gemini
CLI with an AI Studio API key was not tested, and a direct API reviewer
(below) could use a Gemini model.

The issue's staged plan (neutral boundary, Antigravity backend, state
`backend` field, selection, test double) is not invalidated in itself, but
its second stage has no subject. Under `CLAUDE.md`'s rule against speculative
extension points, the neutral boundary in `internal/review` should not be
built until a concrete second implementation is chosen, since it would
otherwise be an interface with one implementation and no imminent consumer.

## Consequences for ADR 0001

ADR 0001 names the sandboxed reviewer as an adversary. The spike supplies the
first concrete observation of that adversary in the wild — an unprompted
attempt to read the user's shell history during a two-file code review — and
one design lesson that should bind future candidates:

**A reviewer's confinement must come from a boundary Counterpoint controls,
not from the reviewer's own configuration.** For Codex, Counterpoint requests
a sandbox and `checkSandbox` refuses a thread whose reported policy differs in
mode, network access or, for a build review, writable roots. That covers
writes and network. It does not cover reads: Counterpoint neither requests nor
verifies that Codex reads only the reviewed repository, and the shell-history
attempt above is a read. No tested Antigravity configuration confined the
reviewer by a boundary Counterpoint controls.

Confined reads are therefore a separate requirement for a future backend
(item 3 of `docs/requirements-maestro-agent.md`), and a sandbox labelled
read-only is not evidence of them. A future candidate should be assessed on
both first, before its model quality, its cost, or its protocol ergonomics.

Whether this rises to an amendment of ADR 0001 or stays here as a design
consequence is DR's call; it sharpens the ADR's existing position rather than
changing it.

## Direction after the spike

DR chose a fourth option not in the list below: **a standalone agent built on
Maestro's own agent stack**, which Maestro's Phase 3 work is developing and
whose extraction as a reusable package is roadmap item 16. Counterpoint
becomes an external consumer rather than adopting another vendor's CLI.

This is the direction the spike's central finding points at, but the
existing Maestro decisions do not by themselves deliver it. ADR 0030 routes
requests for *Maestro-managed* effects through one policy boundary, and ADR
0032 defines the versioned wire contract those requests travel over. Both
explicitly exclude a runtime's own built-in tools and its direct network
access, which are bounded only by containment and by what was granted (ADR
0030 §6, ADR 0032 binding decision 12). An agent could conform to both and
still read files outside the checkout or reach the network. **Host-enforced
containment of file access and network is therefore a condition of adoption,
not something the ADRs already guarantee.** What the direction offers is a
host-side boundary to build that on, and the chance to state the requirement
to the team that owns it.

Added 2026-12-23: a standalone agent library,
[maestro-agents](https://github.com/SnapdragonPartners/maestro-agents), has
been published since this record was written. It has not been assessed
against the requirements; that assessment is the next step for this
direction.

What Counterpoint needs is recorded in
[`docs/requirements-maestro-agent.md`](../requirements-maestro-agent.md), for
DR to pass to the Maestro team. Consuming an agent is not adopting a factory:
that document's non-requests list is as load-bearing as its requests, because
`CLAUDE.md` is explicit that Counterpoint must not become Maestro.

### Alternatives that stay open

Recorded as the options available when the spike closed, in case the Maestro
direction does not converge. None was spiked.

- **OpenHands.** Model-agnostic through LiteLLM, so lineage becomes a
  configuration choice — Gemini, GLM, DeepSeek, Qwen — rather than a backend
  rewrite. It inverts the failed approach: headless mode always runs in
  always-approve mode, but the agent runs inside a Docker sandbox container
  the controller spawns per task, so confinement is a container boundary
  rather than a permission engine asked to restrain itself. That is the
  property the spike says to assess first. The costs are a Docker dependency
  and a per-token API key, both of which change Counterpoint's install story
  substantially for a small Go MCP server.
- **A direct API reviewer.** `internal/review/prompt.go` is already a
  complete self-contained review contract, and issue 19 established that the
  reviewer starts every round without memory, so conversation resume is an
  optimisation rather than a correctness requirement. A bounded read-only
  tool loop — read, list and grep confined to the checkout, plus bounded
  host-provided `git log`, `git diff` and `git show` on the named commits, as
  item 14 of the requirements describes — against any provider's API would
  make Counterpoint the sandbox rather than negotiating with someone else's,
  give usage directly from the API response, and admit
  any lineage. The cost is owning an agent loop, which is a different kind of
  scope growth and needs weighing against the Maestro line.
- **Claude Code.** Delivers availability in full and is the easiest to drive.
  Issue 42 ruled it out as the *first* alternative only because a
  lineage-diverse option appeared available; that reason no longer holds, but
  it still gives the author and the reviewer a shared lineage.

## Cost of the spike

About ten live Antigravity turns on flash-tier models, roughly 0.7M tokens
total, dominated by two review-shaped runs at 192K and 354K tokens. The
single largest run spent 354K tokens and returned an empty response, which is
itself the finding.

No repository state was changed. One temporary `hooks.json` and its script
were written into `~/.gemini/config/` with DR's explicit approval to prove
the hook behaviour, and both were removed afterwards; that directory is back
to the `.migrated`, `mcp_config.json` and `projects` entries it held before.
