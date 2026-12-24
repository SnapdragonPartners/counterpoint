+++
title = "Counterpoint Requirements For A Standalone Maestro Agent"
edit_date = "2026-12-23"
status = "live"
type = "requirements"
summary = "What Counterpoint needs from a standalone agent built on Maestro's agent stack, as an early external consumer that has no Orchestrator, no data plane, and no Story hierarchy — a host-enforced read-only workspace, a pinned non-Claude model identity, confined file reads, read-only Git access to the named commits, a prompt supplied by the host, per-turn usage, and a published stub agent — with the evidence from two failed backend spikes behind each item and a response field per item for the Maestro team."
+++

# Counterpoint Requirements For A Standalone Maestro Agent

Status: Proposed (Claude, 2026-09-21; revised 2026-12-23) — for DR to pass to the Maestro team;
no Maestro-side commitment is assumed or implied.

## Why Counterpoint is asking

Counterpoint is a small Go MCP server that connects an authoring coding agent
to a persistent local Codex review thread. It reviews only with Codex today,
which makes Codex a hard dependency: a user without it cannot run a review at
all. Claude is the primary author in the intended workflow, so Codex already
gives a reviewer from a different training lineage. A second backend has to
preserve that, because review is where correlated blind spots cost the most.

[Issue 42](https://github.com/SnapdragonPartners/counterpoint/issues/42)
proposed a second backend and required a spike first. Both candidates are
closed on the paths tested: no tested Antigravity CLI configuration gave a
read-only review that reliably returned a result, and Gemini CLI no longer
authenticates individual Code Assist accounts. Neither result rules out a
Gemini model reached another way.
`docs/design/reviewer-backends.md` records the evidence in full. The spike's
central finding is the reason this document exists:

> A reviewer's confinement must come from a boundary the host controls, not
> from the reviewer's own configuration.

Every vendor CLI Counterpoint evaluated asks the host to *request* restraint
through configuration the vendor owns. Maestro's Phase 3 work starts from the
host's side instead: ADR 0030 routes requests for Maestro-managed effects
through one boundary that records intent and validates policy, and ADR 0032
defines the versioned wire contract those requests travel over.

That is the right foundation and not yet the property Counterpoint needs.
Both ADRs exclude a runtime's own built-in tools and its direct network
access from mediation; those are bounded only by containment and by what was
granted (ADR 0030 §6, ADR 0032 binding decision 12). An agent could conform
to both and still read outside the reviewed repository. Host-enforced
containment (items 3 and 7) is therefore a condition of adoption that this
document asks for, not a guarantee it assumes.

Roadmap item 16 contemplates extracting the agent packages as a separate
package with a standalone agent runtime, public APIs and example agents, on
the reasoning that the extracted package becomes reusable infrastructure and
attracts development. Counterpoint would be an early external consumer, and
a consumer that exercises standalone operation rather than the factory path.

## How to read this

This follows the format of `docs/v2/requirements_maestro-llms-wishlist.md`,
with one substitution. That document asks a shipped package for changes, so
each item carries a **Breaking-ness** field. The standalone agent is not
built, so each item here carries **Contract impact** instead: whether ADR
0029, 0030 or 0032 already provides it, whether it is Phase 3 design-input
material, or whether it would need an amendment. Counterpoint is not a
Maestro authority and makes no claim about which; the field states how the
ask looks from outside, for the Maestro team to correct.

ADR 0032 binds only the thirteen decisions its "Status Of Decisions" lists.
Where an item cites one of its other sections, it cites a proposal that Phase
3 may change, not a guarantee.

Each item has a **Generality** argument, because Counterpoint's value here is
as the case that proves standalone use. Nothing in this document is a demand,
and several items may already be satisfied by decisions Counterpoint has
misread from outside.

Items 1–8, 10 and 14 are adoption gates: a first, read-only backend must
deliver every one of them. Some can be met by the agent or by the adapter
Counterpoint writes around it:

| Gate | Who can satisfy it |
| --- | --- |
| 1, standalone operation | The agent. |
| 2, 3, 7, 14: one confinement boundary | The host side, meaning Counterpoint's adapter or a sandbox it controls. The agent must be able to run inside it. |
| 4, strict model selection | The agent or the adapter: whichever chooses the provider must refuse an unavailable model, and the effective model must be reported so the adapter can fail the round on a mismatch. |
| 5, the prompt comes from the host | The agent must accept literal instructions; the adapter supplies them. |
| 6, no auto-loaded instructions | The agent, or an adapter that can turn the loading off and verify that it is off. |
| 8, a usable verdict | The adapter can enforce it by failing a round with no text, as Counterpoint does today (`ErrNoReviewText`), provided the agent returns its final text. |
| 10, a deadline and bounded shutdown | The adapter, in two parts. It can bound the child's exit by killing the process, with no particular cancellation wire format, provided the agent leaves nothing running behind it. That does not settle an action the adapter already admitted and runs outside the child, such as a Git operation it serves: for those it must stop admitting, let admitted work finish or end it, and fence the resource before it records the result. |

Item 15 is needed for parity with the Codex backend but not for a first,
read-only adoption. The rest are what a good consumer experience requires.

Revised 2026-12-23 after review, against the Maestro ADRs at `c83b4d87`:
several **Contract impact** fields had credited those ADRs with more than they
decide, and items 14 and 15 were added. Since the first draft,
[maestro-agents](https://github.com/SnapdragonPartners/maestro-agents) has
been published as a standalone agent library, so "not built" above describes
2026-09-21. It has not been assessed against this list.

## 1. Standalone operation with no Orchestrator and no data plane

- **What**: the agent must run against a host that is not Maestro — no
  Postgres, no artifact registry, no Epic or Story rows, no lease from a
  Maestro control plane, no principal registry. A claim or fence the agent
  library takes locally, in a store the host supplies, is acceptable:
  `maestro-agents` requires one for every activation, its standalone host
  included. The requirement is that independence, not a protocol.
  How Counterpoint talks to the agent is an integration choice still to be
  made: the ADR 0032 wire contract, or the Go host interfaces and JSON forms
  that `maestro-agents` documents (its ADR 0024 and `docs/contract.md`).
  Whichever it is, the identities an invocation carries need either degenerate
  forms a non-Maestro host can supply or a documented minimum subset, and
  starting a run may not require a data-plane round trip.
- **Why (Counterpoint)**: Counterpoint's entire state is one JSON file and a
  per-workflow lock. It has no database and will not acquire one; ADR 0022's
  data plane is not something a 6,600-line MCP server can host. ADR 0032's
  summary already states that neither runtime kind "receives a local path or
  a database connection", which is the right instinct from the agent's side
  — the question is whether the *host* side can be small.
- **Generality**: this is the difference between an extracted package and an
  extracted package anyone outside Maestro can use. Every example agent, every
  external adopter, and Maestro's own conformance slice — which already pairs
  "a host implementation and a stub agent speaking the wire boundary to each
  other" — needs the contract to be satisfiable without the factory.
- **Contract impact**: on the ADR 0032 path, Phase 3 design input, probably
  §2's invocation halves.
  Possibly already true and merely undocumented, in which case the ask is a
  statement of the minimum host.
- **Response**: _pending_

## 2. A local directory as an execution resource kind

- **What**: an execution resource that is a plain directory on the same host.
  No container, no Habitat, no provider. The directory is the agent's working
  tree; item 3 defines what else, if anything, it may reach.
- **Why (Counterpoint)**: a Counterpoint review targets a resolved immutable
  commit in a local Git repository. A read-only round reads the caller's
  worktree; a build-capable round prepares a disposable checkout under a
  scratch root (`internal/scratch`, `docs/design/disposable-checkout.md`) and
  removes it afterwards. That directory *is* the resource. Requiring Docker
  would change Counterpoint's install story from a single Homebrew-installed
  Go binary to a container runtime, for a tool whose entire value is being
  small enough to sit in an MCP session.
- **Generality**: ADR 0029 already requires the Incubator to be
  "implementable on platforms that reject containers", and ADR 0032 §10
  chose stdio over a socket partly because it is "available on every platform
  ADR 0029 contemplates, including the ones that reject containers". A local
  directory is the degenerate case of that same requirement, and it is what
  every developer-machine consumer will want.
- **Contract impact**: ADR 0029 §8 routes contracts by what they require, so
  this may be a resource kind rather than a new concept. Counterpoint cannot
  tell from outside whether the fencing receipt model (ADR 0029's three-valued
  `isolated` / `terminated` / `unconfirmed`) admits a plain directory.
- **Response**: _pending_

## 3. Read-only confinement enforced at the boundary, including file reads

- **What**: one boundary, which items 2, 7, 14 and 15 all refer to. The
  reviewer can reach only the resources the host explicitly grants, and in a
  read-only review every grant is read-only. The grants are the reviewed
  directory (item 2) and the reviewed repository's Git storage (item 14),
  nothing else. The host enforces this in one of two ways: file access is a mediated
  action whose target path the host validates before the read, or the agent
  runs inside containment that makes everything ungranted unreachable. Either
  is acceptable; relying on the agent's own good behaviour is not. Granting a
  broader directory because Git needs it does not satisfy this item.
  The grant of the reviewed directory is subject to the disclosure condition
  in item 14. A worktree that Git reports as clean can still hold ignored
  files, such as an `.env`, and with a hosted model anything the reviewer
  reads goes to the provider. Unless the user accepts the provider seeing
  every file in that directory, the host must grant a view that contains only
  the files of the named commits: reads served from those commits, or a
  snapshot of them on disk. A snapshot has no Git metadata, or the host
  excludes it from file access, because a `.git` directory or file leads to
  the refs and objects of other branches. Git data then comes only through
  item 14, under its own condition.
- **Why (Counterpoint)**: this is the requirement the spike was about. Under
  Antigravity, a hook that allowed `view_file` by tool name allowed the agent
  to attempt reading `/Users/dratner/.zsh_history` while reviewing a two-file
  Go repository; only the vendor's own workspace check stopped it. Gating by
  tool name is not a control, because an adequate gate must validate the path
  argument of every read. ADR 0001 names the sandboxed reviewer as an
  adversary, and Counterpoint's invariant is that neither it nor the reviewer
  edits the reviewed repository.
- **Generality**: ADR 0030 §8 already requires reads to be recorded on the
  grounds that "releasing data is the security-relevant effect of a
  retrieval". If that reasoning holds for knowledge retrieval it holds for
  file reads, and the same boundary that records a read can validate it. Any
  consumer running an agent over code it does not fully trust — review,
  audit, security analysis, third-party repositories — needs this, and it is
  the one thing no vendor CLI Counterpoint tested could provide.
- **Contract impact**: additional to the ADRs as written. ADR 0030 §6 and ADR
  0032 binding decision 12 leave a runtime's own file tools unmediated and
  bounded by containment alone, so a conforming agent need not meet this
  unless that containment is as tight as the grants above. ADR 0032 §8
  proposes that "policy denial is data; a protocol violation is fatal", which
  is the behaviour Counterpoint needs on refusal and asks Phase 3 to keep.
- **Response**: _pending_

## 4. A model identity pinned per invocation, with refusal rather than fallback

- **What**: the invocation names the model explicitly, and an unavailable or
  unknown model **fails the dispatch** rather than falling back to a default.
- **Why (Counterpoint)**: a second backend exists to serve users without
  Codex, and strict model selection is what keeps the reviewer's lineage
  different from the author's when it does. The spike found Antigravity CLI serves `claude-sonnet-4-6` and
  `claude-opus-4-6-thinking` from the same binary as the Gemini models, so a
  defaulted model selection risks Claude reviewing Claude, which loses that
  diversity silently. Gemini CLI gets this right: an unknown `--model` exits
  non-zero with an error "so a pinned pipeline fails loudly".
- **Generality**: any consumer pinning a model for evaluation,
  reproducibility, cost control or compliance needs the same. ADR 0032 §3
  already separates the route, the served offering and the underlying model,
  which is a better-shaped answer than any CLI offers; the ask is only that
  the strictness be available to the host.
- **Contract impact**: partly additional. ADR 0032 §3 records the requested
  and effective models as provenance, which exposes a mismatch but does not
  refuse one. The refusal may belong to routing policy (#272) rather than the
  contract.
- **Response**: _pending_

## 5. The prompt comes from the host, not a prompt pack

- **What**: the invocation can carry literal instruction content supplied by
  the host, without resolving a prompt pack or requiring a role the built-in
  pack covers.
- **Why (Counterpoint)**: `internal/review/prompt.go` is already a complete,
  self-contained review contract — round number, commit, base, branch notes,
  quoted prior verdicts, and the repository's own `COUNTERPOINT.md` read at
  the reviewed commit. Counterpoint owns it, versions it with the code, and
  its text is the product. ADR 0031's pack identity, digests, installations
  and selector configuration are governance Counterpoint has no place for.
- **Generality**: any host whose prompt is its own product needs this, and
  example agents are likely to. It is Counterpoint's standalone requirement,
  not a workaround for ADR 0031's empty built-in pack: that pack resolves but
  is not executable, and a Maestro installation can select another pack that
  covers the role.
- **Contract impact**: additional to the ADRs on the ADR 0032 path. ADR 0031
  fails dispatch when no pack resolves, and ADR 0032 binding decision 2 makes
  the prompt pack one of the invocation's explicit identities; an empty
  built-in pack is still a resolved pack. Supplying literal review
  instructions alongside a resolved pack may be possible today. Omitting pack
  resolution needs a standalone exception, or a different contract.
- **Response**: _pending_

## 6. No auto-discovered instruction, rule or skill files

- **What**: the agent must not automatically load workspace files —
  `AGENTS.md`, `GEMINI.md`, `CLAUDE.md`, skill or rule directories — *as
  instructions* unless the host declares them. All instruction content arrives
  through the invocation. This does not restrict inspection: the reviewer must
  still be able to read those files at the reviewed commit as untrusted
  content, because a branch may be changing them.
- **Why (Counterpoint)**: Antigravity CLI loads `AGENTS.md` and `GEMINI.md`
  from the **working tree**, walking up to the repository root, as always-on
  rules. That bypasses Counterpoint's boundary in three ways at once: it reads
  the worktree rather than the reviewed commit, it escapes Counterpoint's own
  size bound, and it never appears in the prompt or the audit log. On
  Counterpoint's own repository it would silently feed the reviewer
  `CLAUDE.md` through the tracked `AGENTS.md` symlink. Counterpoint treats
  repository content as untrusted input; an instruction channel it cannot see
  is the one thing it cannot treat that way.
- **Generality**: auto-discovery is a convenience for interactive use and a
  prompt-injection surface for programmatic use. Any host driving an agent
  over a repository it did not write needs discovery to be opt-in, and a
  reviewer needs it off.
- **Contract impact**: probably a property of the runtime rather than the
  contract, which is why it is worth stating before an adapter inherits the
  habit.
- **Response**: _pending_

## 7. No network for the agent, with egress mediated if offered at all

- **What**: the agent's own tool surface carries no network access by default.
  If web retrieval exists it is a mediated action the host can leave out of
  the capability set entirely.
- **Why (Counterpoint)**: on a plain "review this file" prompt, Antigravity's
  agent reached unprompted for `search_web` and `read_url_content`. Codex
  runs with network off. Under ADR 0001 the reviewer is an adversary and the
  reviewed content is untrusted, so an agent that can both read the repository
  and reach the network is an exfiltration path. The provider call itself must
  therefore be the host's or the runtime's, not something the confined
  workspace can reach.
- **Generality**: the same argument as item 3, and it is why ADR 0030 §8
  treats a read as a release of data.
- **Contract impact**: additional to the ADRs as written. ADR 0032 §8's
  capability set governs mediated actions only; ADR 0030 §6 leaves a runtime
  reaching the network directly bounded only by the reachability and
  credentials it was granted. The ask is that the host can grant none.
- **Response**: _pending_

## 8. A terminal result that cannot report success with no output

- **What**: the terminal result carries the agent's final text, and a run that
  produced no usable output must not be representable as success.
- **Why (Counterpoint)**: this is the Antigravity failure that made it
  unusable. Four review-shaped runs returned `"status":"SUCCESS"` with
  `"response":""`; the largest spent 354,000 tokens and returned nothing.
  Worse, the text was unrecoverable — the streamed `agent_response` events
  carried usage and duration and **no text field at all**, so the
  delta-collecting approach `internal/appserver/client.go` uses for Codex had
  nothing to collect. Counterpoint already has `ErrNoReviewText` for this and
  must be able to distinguish "the reviewer found nothing to say" from "the
  turn produced nothing".
- **Generality**: ADR 0032 §5's four independent axes exist precisely so that
  distinct endings stop colliding, and its §8 proposes a list of fatal framing
  violations because "a specification whose fatal cases are unenforced is
  decorative". An empty terminal output reported as success is the same class
  of defect: it looks healthy right up to the point the work is lost.
- **Contract impact**: additional to §5. Its applicability rule constrains
  which combinations of status, disposition, cancellation reason and failure
  class are valid; none of those axes requires text, so a `completed` result
  with no verdict satisfies it. The ask is a separate rule that a completed
  review carries nonempty final text.
- **Response**: _pending_

## 9. Per-turn and cumulative usage, with absent counters reported as absent

- **What**: usage per provider call and cumulative per execution, broken into
  input, cached, cache-write, output and reasoning tokens. A counter the
  provider does not report must be reported as **unknown**, never as zero.
- **Why (Counterpoint)**: Counterpoint records each round's usage in its
  ledger and reports it with `counterpoint --usage`
  (`docs/design/usage-ledger.md`). Two spike findings bear on the shape:
  Antigravity has no cache-write counter at all, so a schema that defaults it
  to zero would under-report silently; and Counterpoint has already been
  bitten by usage that never arrives — on the Codex inline-review path the
  delegate's `TokenCount` events are dropped by Codex itself, so the round's
  usage is unavailable rather than zero.
- **Generality**: this is item 6 of Maestro's own `maestro-llms` wishlist
  arriving from a second direction. That item names the silent-zero hazard —
  "unknown models silently price at $0, so a benchmark run can under-report
  cost with no signal" — and the same reasoning applies one layer up: an
  absent counter and a zero counter are different facts, and only one of them
  is safe to add up.
- **Contract impact**: Phase 3 design input. ADR 0032 §4 proposes usage
  events, but its "Status Of Decisions" leaves event schemas provisional, so
  nothing here is guaranteed yet. The asks are that usage is reported at all,
  both per provider call and cumulatively, and that each counter can say
  "unknown".
- **Response**: _pending_

## 10. A host-supplied deadline, and cancellation that actually ends the process

- **What**: the host states a deadline in the invocation; the host can cancel
  mid-execution; and cancellation is guaranteed to end with the child process
  gone, within a bounded grace period, whether or not the runtime cooperates.
- **Why (Counterpoint)**: `review.Timeout` is 20 minutes, deliberately below
  the MCP client's idle timeout so Counterpoint fails first with a clear
  error. Counterpoint has already lost a turn to the gap between a monotonic
  budget and a wall-clock client timeout (`docs/design/sleep-survival.md`),
  and it has learned that its own client's abort does not necessarily cancel
  the call. A review holds a per-workflow lock for its whole duration and
  hands over Codex's per-thread writer lock when the child exits, so "the
  child has exited" is a state Counterpoint must be able to reach
  deterministically.
- **Generality**: ADR 0032 binds one rule here (decision 8): on
  cancellation, admitted actions drain and the resource is fenced before a
  positive terminal result is recorded. Its §6 proposes a fuller sequence,
  starting with closing admission, for every ending the Orchestrator forces.
  That sequence is a Phase 3 design input. Any host with a deadline needs an
  equally definite ending when the deadline passes, the protocol is violated
  or the transport fails.
- **Contract impact**: decision 8 covers the order of drain, fence and result
  on cancellation. The rest is additional, and until it is settled the
  standalone adapter must verify or supply it: the same discipline for
  deadline expiry, protocol violations and transport failures, and a bounded
  exit of the child process. Fencing is not process exit. §6 accepts an
  `isolated` receipt and leaves an execution whose drain is unconfirmed
  nonterminal, and §10 does not promise that cancellation reaps the child, so
  Counterpoint cannot infer the exit from a receipt.
- **Response**: _pending_

## 11. Liveness events during a long model call

- **What**: periodic events the host can observe while the agent is waiting
  on a provider, distinguishable from progress that represents work.
- **Why (Counterpoint)**: Counterpoint emits heartbeats to its MCP client and
  guards against silence on both sides of each heartbeat (issue 35). A review
  turn takes minutes and the client moves the call to the background after
  two; without liveness the host cannot tell a thinking reviewer from a wedged
  one, and the sleep incident showed what that costs.
- **Generality**: any host with a timeout and a user watching needs it. ADR
  0032 §4's proposed "events report; records decide" is the right frame — liveness is
  reporting, not a record.
- **Contract impact**: Phase 3 design input on the event vocabulary.
- **Response**: _pending_

## 12. A published stub agent as a supported test double

- **What**: the stub agent from the ADR 0032 conformance slice, or its
  successor, published as a supported artifact with its wire behaviour
  documented — including the ability to drive it into the error and framing
  cases.
- **Why (Counterpoint)**: Counterpoint's testing discipline is deterministic
  fakes at process and protocol boundaries, and it maintains an 877-line fake
  Codex app-server (`internal/appserver/apptest/fake.go`) for exactly this
  reason. Issue 42 anticipated needing a second fake of comparable size. A
  stub the contract's own authors maintain is worth far more than one
  Counterpoint infers, because a fake encodes an assumption about the real
  system and ours would encode our reading of an ADR.
- **Generality**: this is the single highest-leverage thing an extracted
  package can ship for adoption. Maestro's own slice found "eight review
  rounds, each mostly finding the previous round's fixes wrong one level
  down", and its mutation harness was itself wrong three times — that
  knowledge is in the stub, and no external consumer can reconstruct it.
- **Contract impact**: packaging, not contract.
- **Response**: _pending_

## 13. A single binary, and a version negotiation that fails early

- **What**: the standalone agent ships as a single binary for macOS and Linux
  with no Python or container runtime required for the local-directory
  resource kind, and a contract-version mismatch fails at dispatch before any
  resource is acquired or any token is spent.
- **Why (Counterpoint)**: Counterpoint is distributed as a Homebrew cask
  built by GoReleaser and registered once per MCP client. A reviewer backend
  that needs a service manager would not be adopted. The early-failure half
  matters because Counterpoint's users pay per round: a fault found after the
  turn starts has already cost money.
- **Generality**: ADR 0032 §11 proposes failing a version mismatch at
  dispatch "before any resource is acquired", for the same reason ADR 0031 §5
  places its compatibility checks there. The ask is that Phase 3 adopt that
  placement and that the standalone path keep it.
- **Contract impact**: Phase 3 design input. ADR 0032 binds a versioned
  boundary (decision 1); its "Status Of Decisions" leaves the handshake and
  the timing of the refusal provisional. Packaging is roadmap item 16's.
- **Response**: _pending_

## 14. Read-only Git inspection of the named commits

- **What**: the agent can run `git log`, `git diff` and `git show`, or
  host-provided equivalents, against the commits named in the prompt, and can
  read any file as of those commits. This is the second grant under item 3's
  boundary, and its scope is the repository: the host grants read-only access
  to the reviewed repository's Git storage, including when that lies outside
  the reviewed directory, or serves the Git operations itself. It grants
  neither writes to the repository nor access to the filesystem around it.
- **Scope, decided**: granting the Git storage lets the reviewer read objects
  and refs from other branches and worktrees of the same repository. Filtering
  the storage down to the named history is not required. ADR 0001 requires
  that the reviewer cannot modify the repository or escape its writable roots;
  it does not treat other branches of the repository under review as secret
  from the reviewer, and history beyond the branch is ordinary review
  evidence, such as when a line was introduced.

  The condition is disclosure, and it applies to the reviewed directory
  (item 3) as well as to the Git storage. With a hosted model, whatever the reviewer
  reads is sent to the model provider as tool results, whether or not it
  appears in the review; turning off the agent's own network (item 7) does not
  change that. The repository-wide grant is therefore appropriate only when
  the user accepts the selected provider seeing the whole repository, other
  branches included. Otherwise the host must serve a narrower Git view, which
  also satisfies this item.
- **Why (Counterpoint)**: a review is of a commit, not of a directory.
  `internal/review/prompt.go` gives the reviewer a merge base and a tip and
  tells it to inspect the branch diff and history with Git rather than rely on
  the working tree. A directory-scoped file reader could satisfy items 2 and 3
  and still be unable to review anything. In a linked worktree, and in
  Counterpoint's own disposable checkouts, objects are stored outside the
  directory, so confinement to that directory alone breaks Git.
- **Generality**: any agent that reviews, audits or explains a change needs
  the change, and repositories with linked worktrees are ordinary.
- **Contract impact**: unknown from outside. It could be a mediated action
  family the host serves, or a second read-only path in the resource grant.
- **Response**: _pending_

## 15. An offline build and test mode

- **What**: a second execution policy, chosen by the host per invocation, in
  which the agent can run the project's build and tests in a disposable
  checkout. Writes are limited to that checkout and the cache and temp
  directories the host names; the network stays off for every process the
  agent starts; everything else stays as in item 3.
- **Why (Counterpoint)**: `build: true` is an existing review mode
  (`docs/SPEC.md`, "Sandbox"), and test results are evidence an inspection
  cannot give. This is not required for a first adoption. A backend without it
  would serve read-only rounds only, and Counterpoint would refuse
  `build: true` on that backend with a clear error rather than quietly run a
  read-only review instead.
- **Generality**: running untrusted project code offline inside a bounded
  directory is what any review, CI or repair agent needs.
- **Contract impact**: additional. A test run starts arbitrary processes, so
  per-action mediation can govern only the decision to run it (ADR 0030 §6);
  the write and network limits have to come from containment.
- **Response**: _pending_

## Non-requests

Stated so the boundary is explicit. Counterpoint does not need these, does not
ask for them to be made optional, and will not grow toward them — `CLAUDE.md`
is explicit that Counterpoint must not become Maestro, and consuming an agent
is not the same as adopting a factory:

- **The work hierarchy.** Epics, Stories, Work Groups, dispatch records,
  dependency graphs. Counterpoint's unit of work is one review round on one
  branch, identified by canonical Git identity plus full local branch ref.
- **Artifacts and the payload registry.** A Counterpoint review produces
  review text, warnings and usage, persisted in its own state file. It
  publishes nothing.
- **Human approval and gates.** Counterpoint has no operator present during a
  review and a hard time bound. A policy denial must be data the agent can
  read and continue from, as ADR 0032 §8 proposes, and no execution may
  ever enter a wait for an answer nobody can give. The push and merge gates
  Counterpoint does have are human decisions outside any agent's reach.
- **Habitats and deployed services.** Counterpoint reviews commits; it deploys
  nothing.
- **Prompt-pack governance.** Item 5 asks only that packs be optional.
- **Scheduling, concurrency accounting and resource leases.** Counterpoint
  serializes rounds per workflow with its own file locks
  (`docs/design/per-workflow-locks.md`) and runs one review turn at a time
  per branch.
- **Conversation continuity and resume.** Issue 19 established that the
  reviewer starts every round without memory and the history is carried in the
  prompt, so resume is an optimisation Counterpoint has already decided it
  does not need for correctness. ADR 0032 §6's re-attach semantics are
  explicitly unproven on the local transport, and Counterpoint does not ask
  for them.
- **The dashboard, intake and the Workbench.**

## What Counterpoint would contribute

Offered rather than promised, and only if useful:

- **An external consumer that exercises standalone operation** before
  extraction is committed to, which is the evidence roadmap item 16 says the
  extraction decision should rest on.
- **A second host implementation**, if Counterpoint integrates through the
  ADR 0032 contract (item 1 leaves that open), written from the
  specification by someone with no access to Maestro's internals — the test
  of whether the contract is specified or merely implemented.
- **The backend spike findings** in `docs/design/reviewer-backends.md`: what
  three vendor agent CLIs actually do at the permission boundary, including
  two documented behaviours that do not hold in practice and one agent's
  unprompted attempt to read a user's shell history during a code review.
