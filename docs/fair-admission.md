# Fair admission for new and returning work

**Proposal and offline experiment.** Share one queue per compatible physical pool
across hosts. Keep the decision to run with the consumer, serialize workspace use
at the host and let the provider decide when resources fit. A grant conveys
capacity only. This proposal changes no runtime behavior or quotas.

For example, a consumer records an answer while paused. A sibling still needs a
terminal. Only the terminal can request compute. Later, when the pause and all
other holds clear, the original run can use the same allocation to deliver its
next action to the original session. Losing the answer notification changes
nothing. Losing proof of delivery blocks a second send.

## What exists and what is missing

Use [workspace metadata](workspace-metadata.md) to select execution and existing
catalog, readiness and authorization checks to validate it. Workspace, session
and queue observations can trigger a read. A metadata patch lacks atomic
compare-and-set. Open hooks cannot protect a send to an already open session.
A stored conversation handle alone cannot guarantee native session continuity.

On the [Stack controller at e2777e4](../internal/controller/controller.go),
`Launch` checks the profile and locks the workspace. [#179](https://github.com/lerenn/paseo-kubernetes-sandboxes/pull/179)
removed the fleet claim count cap. [#174](https://github.com/lerenn/paseo-kubernetes-sandboxes/pull/174)
handles transient capacity responses from older backends without preserving
global queue position. A deferred start journal can keep provisioning new
workspaces. Returning work must bypass creation, setup, kickoff, replacement
agents and replay of previous steps. Leave rollout replacement and guest leases
to their existing owners.

**Host prerequisites.** Require a durable intent journal, authenticated owner
epochs, a barrier covering all opens, sends, commands, setup and background
users, conditional close, and proof that the exact native session can resume
without fallback. Keep decisions, timers, subscriptions and ownership intact.
History, status reads, health checks and notifications create no demand.
A host lacking any guarantee must leave this mode disabled.

**Provider prerequisites.** Require one authoritative route, durable capacity
accounting, conditional allocation and lookup by operation ID under fenced
leadership. Reuse [handoff and writer retirement](controller-lease-leadership.md).
Missing identity, unknown writers, live streams, teardown, uncertain detach or
an unverified volume veto replacement. Retain every volume including caches,
shared home, session and Docker state. Treat writable layers, Git overlays,
sockets, detached services and guests as potential state. A lease timeout or
deletion request cannot certify retirement. `Stop` can mark Docker state for
teardown. This design never calls it or authorizes release. No current workspace
is assumed safe to suspend.

## Optional host contract

Proposed typed operations, exposed through the host's public extension surface.
The host authenticates the connection and issues an opaque handle scoped to
host, project, workspace, consumer, owner and epoch. Check that scope on every
operation, including reads. Keep workflow internals and secrets out of provider
storage. Neither side imports the other, reads its files or calls it directly.

```text
discover(workspace, routeRevision) -> version, authority, guarantees, validUntil
demand(handle, intent, generation, digest, requirements) -> id, revision, state
withdraw(handle, id, generation) -> tombstone
status(handle, id) -> revision, state, reason, eligibleSince, retryAfter
receipt(handle, operation) -> committed(binding, result) | unknown | fencedAbsent
```

Negotiate version 1 only when host, gateway and selected provider agree on
the guarantees above, including retention and receipt lookup. Revalidate at
each commit. With either plugin absent, ordinary standalone use continues.
An opt-in request with missing, stale, incompatible or ambiguous authority stays
blocked on its original route. Never silently substitute local execution,
another provider, a clean workspace or a blank session. Downgrades preserve
outstanding records. Recovery requires restored evidence or explicit resolution.

| Durable identity | Scope and conflict rule |
| --- | --- |
| Intent | Authenticated consumer, host, project, run or task and stable transition ID. Bind the original owner epoch, workspace, route generation, next action, revision, session, eligibility time and expiry. Compare canonical contents on retries. |
| Demand | One record per intent. A duplicate receives its previous result. Reject changed content or old generations. Withdrawal fences that generation, including delayed decisions. Preserve the tombstone across restart. A new action needs its own authorized transition. |
| Allocation | One per globally identified workspace and route generation. Coalesce only matching binding, isolation, privilege and resource requirements. Share physical cost once. Keep sibling order, authorization, withdrawal and send receipts independent. |
| Send | Stable intent and action digest bound to the exact allocation, writer and session. A leadership change fences old writes. A settled receipt survives a leader change. Ownership transfer increments the epoch and blocks stale sends pending explicit reconciliation. |

## From a decision to a receipt

1. Atomically record the decision and pending continuation. Recompute actual
   readiness from authoritative records. A pause, gate, safety stop, missing
   approval, unmet dependency, pending report, future timer or exceeded limit
   prevents admission. A prompt has its own identity and authorization.
2. Persist eligible demand. Before reserving capacity and again before committing
   a writer, recheck all holds, ownership, revision, scope, expiry, authorization,
   limits and route under the barrier. Bind a fenced reservation to the selected
   candidate. Account for provisioning immediately. Look up the conditional
   provider operation before retrying. Require the exact writer and grant.
3. Validate original session and workspace evidence. Claim delivery once. Repeat
   all checks at the final send boundary. Linearize races at that barrier.
   Withdrawal first prevents a send. A send first requires reconciliation even
   if cancellation follows. A sibling may still need the allocation. Preserve
   any uncertain or unused allocation for its lifecycle owner.
4. Save the verified result. An outstanding send claim after a crash can mean
   the effect already happened. Query the destination with the original ID.
   Accept only a matching receipt. Missing or conflicting evidence requires a
   visible hold for the action owner. Never retry a prompt or external effect to
   learn its outcome. Only definitive fenced absence could permit a separate
   authorized retry. The fixture takes the conservative hold in that case too.

On startup, leadership change and a bounded periodic scan, rebuild pending work
from each owner's journal. Reconcile source decisions, withdrawals, reservations,
grants and send receipts before accepting new work. Events only accelerate
that scan. Ignore stale versions and rescan after gaps. Retry known pre-effect
transient failures with bounded backoff and original queue age. Surface the
reason and responsible owner on exhaustion. Approval and expiry clocks continue
throughout. No unstarted attempt consumes execution time.

## Scheduling experiment

Each provider leader orders work from all hosts sharing a compatible pool.
Account for topology, attachment limits, existing provisioning, retained
storage and the difference between creating and reattaching a claim. Use
provider-issued sequence numbers and a trusted eligibility clock. Siblings
cannot multiply tickets or borrow another consumer's priority. Recompute
from the oldest eligible compatible demand when a sibling withdraws.

All numbers below are proposals in virtual ticks. The fixture reduces fit to
one resource and uses three authorized priority levels.

1. Skip incompatible, impossible and temporarily ineligible requests. Show a
   reason for each. Rank feasible requests by `min(2, priority + wait / 4)`
   with integer division. Break ties within each class by eligibility then
   stable sequence.
2. At the top rank, prefer returns while the oldest fresh request has waited
   fewer than eight ticks. Then use oldest first. After two consecutive returns,
   give the next equal-rank turn to fresh work if present. Persist the counter
   with committed grants. Retries leave it unchanged.
3. If the winner fits the pool but lacks free space, repeat selection among
   jobs that fit now. Once the winner has waited eight ticks, stop backfilling
   and let active jobs finish. Recompute on eligibility changes. Never preempt.

Progress assumes finite service, a working leader, recurring capacity and a
finite number of earlier requests. An eligible request reaches the highest
rank after at most eight ticks. Each class then advances in age order, the
return preference expires, and an aged winner can drain the pool. Overload
can still grow waits without bound. Impossible sizes and indefinite holds
have no progress guarantee.

## Reproduce offline

```sh
GOTOOLCHAIN=local GOPROXY=off go test -count=1 -v ./internal/admissionsim
```

[The load fixture](../internal/admissionsim/fairness_test.go) injects one
fresh and one returning request per tick for 120 ticks across two hosts.
Every thirteenth sequence number needs all four units. Other jobs need one.
Each grant occupies its units for two ticks. A five-unit request stays at
the head of the input. All feasible arrivals in the first 40 ticks progress
before arrivals stop. The table includes the final drain, with nearest-rank
waits from eligibility to grant.

| Class | Granted during arrivals | Total | p50 | p95 | Maximum |
| --- | ---: | ---: | ---: | ---: | ---: |
| New | 95 | 120 | 17 | 30 | 31 |
| Returning | 94 | 120 | 17 | 30 | 32 |

[Protocol](../internal/admissionsim/protocol_test.go) and
[recovery](../internal/admissionsim/recovery_test.go) fixtures isolate a single
selected allocation from scheduling. They model atomic journal writes as
in-memory transitions and crash by dropping volatile rights and advancing
the term. The eight cuts span the initial state through settlement. An extra
case separates an effect from its lost confirmation. The tests interleave
workers deterministically and check actual simulated sends and writer starts.
They cannot establish real persistence, distributed fencing, session recovery,
cluster performance or reclaimable capacity. The standalone cases check
only the admission boundary when a participant is absent. Preserving ordinary
standalone functionality is a contract requirement for a future implementation.
