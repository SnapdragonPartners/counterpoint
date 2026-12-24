# Pinning the reviewer's model

Design record for
[issue 50](https://github.com/SnapdragonPartners/counterpoint/issues/50).

Status: Proposed (Claude, 2026-12-23)

## Problem

Reviews used whatever model Codex chose. The Codex desktop app writes its
model to the top-level `model` in `~/.codex/config.toml`, the file the CLI
reads, so a change in the app reached reviews. It happened twice, on
2026-11-30 and 2026-12-23, and both times reviews failed until the file was
edited by hand. The second time the error was "model is not supported when
using Codex with a ChatGPT account".

Investigating the second time showed two things the issue did not know:

- **The app changes models by itself.** Its state recorded an upgrade from
  `gpt-6.2-astra` to `gpt-6.3-astra` marked `automatic`. That this upgrade is
  what wrote the shared file is inferred; the write itself was not in the
  logs that remained.
- **The error was misleading.** The account could use the model through the
  app. `model/list` from `codex-cli 0.162.1` stopped at `gpt-6.1-sol`, while
  0.180.0 on the same account listed `gpt-6.2-sol` and both newer Astra
  models. The CLI was too old for the model.

## Why not `-c model=`

The issue proposed a `-c model="<value>"` override and asked whether it
applies on resume. It does not. Observed on `codex-cli 0.180.0`, resuming a
thread last used on `gpt-6.2-sol`, with no turn run:

| Request | Model reported |
| --- | --- |
| no override | `gpt-6.2-sol` |
| `-c model="gpt-6.1-sol"` | `gpt-6.2-sol` |
| `model: "gpt-6.1-sol"` in `thread/resume` | `gpt-6.1-sol` |

Every round after the first is a resume, so the override would have pinned
round one of new branches only. The request parameter works in both calls.
On its own it also reset the thread's effort to the shared file's value; with
Counterpoint's existing `-c model_reasoning_effort` the configured effort
held.

Codex also has a `review_model` setting, which it uses for a review in
preference to the thread's model (`codex-rs/core/src/tasks/review.rs` at
`rust-v0.180.0`). The pin overrides it on the command
line so that a value in the user's file cannot select another model for the
review itself.

## Decisions

- **Opt-in.** Unset keeps today's behavior. Counterpoint has no basis for
  choosing a model for every user, and any built-in name would go stale.
- **Fail closed on a mismatch, before the turn.** The thread call reports the
  effective model. A model can cost several times another, so running on the
  wrong one is worse than not running. The error is not reported as an
  unavailable thread, whose advice is to archive it.
- **Check shape at startup, not existence.** The catalog needs a child
  process, and a model absent from one CLI's catalog can be valid after an
  update.
- **Warn, never switch.** A newer version in the same family is worth
  knowing. Changing to it is the user's decision about cost and behavior.
- **Compare version numbers within a family.** The catalog has an `upgrade`
  field, but it was null for `gpt-6.1-sol` while `gpt-6.2-sol` was listed;
  the two entries that had one were models about to be retired. The catalog's
  default is no guide either: it was an Astra model. Parsing the name is a
  convention rather than a contract, so a name that does not match gives no
  warning instead of a guess.
- **Describe the model the review uses.** Without a pin Codex's own
  `review_model` can differ from the thread's model, so it is read with
  `config/read`, after the catalog and only if there is one. If that fails,
  or the thread reports no provider or no model, nothing is claimed. Only that one
  setting is decoded from the user's Codex configuration.
- **Require `codex-cli` 0.169.0** (DR, 2026-12-23). `model/list` gained
  `modelProvider` in that release (openai/codex `daa69c411`; absent at
  `rust-v0.168.0`). Older versions ignore the parameter and answer with the
  default provider's catalog, and nothing in the response shows it: 0.162.1
  returned its ten default entries for a provider that does not exist. With
  a non-default provider either diagnostic could then be wrong. Refusing at
  the handshake costs no turn. An unrecognized version is let through with a
  log line but without either diagnostic, so that a change in the user agent's format, which the protocol
  does not specify, cannot stop every review.
- **Explain a failure on an unlisted model.** This would have named the cause
  of the second incident. It is attached only when the catalog was read, is not
  empty, and does not list the model, hidden entries included.

## Limits

- An outdated CLI is offered an outdated catalog and gives no newer-model
  warning. The minimum version bounds this but does not remove it.
- `model/rerouted` is not handled. Codex can move a turn to another model and
  says so with that notification; the schema's only reason is high-risk cyber
  activity.
- **A `config/read` or `model/list` response over the 16 MiB message bound
  ends the connection, and the review fails before its turn.** Rounds 2 and 3
  of the review asked for these lookups to be isolated from the review's
  connection, because an advisory check should not be able to stop a review
  and the `config/read` response is the full merged configuration, a
  project's included. The author held that this is disproportionate: the
  bound applies to every response, the configuration file this was developed
  against is 36 KB, the failure is explicit and costs no turn, a pin avoids
  `config/read` altogether, and isolation would mean a second app-server
  process for every review. DR decided on 2026-12-23 to keep the behavior and
  state it in the specification as an exception.

## Rejected alternatives

- **A separate `CODEX_HOME`.** It would isolate the setting and also split
  authentication and the thread store from the app, which breaks the
  archived-thread handoff (issue 8).
- **Always using the newest model of a family.** It would change cost and
  review behavior without anyone deciding to.

## Tests

`internal/appserver` checks that the parameter is sent on start and resume,
that a thread on another model is refused, and catalog paging and its bound.
`internal/review` covers version comparison, malformed names, the warning,
an unreadable or stalled catalog, the failure hint and when it must be
absent, and the pin reaching a fake app-server through the default reviewer
over two rounds. `internal/config` covers the accepted and rejected values,
and `cmd/counterpoint` that the configured value reaches the service.
