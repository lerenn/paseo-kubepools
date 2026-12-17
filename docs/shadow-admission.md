# Shadow admission for parked workspaces

[This package](../internal/shadowadmission) has no runtime entry point. Its
only callers are offline tests. It records conditional capacity decisions on
disk and checks whether a return can use an existing provider receipt. It cannot
launch work, restore files, bind a writer, send a prompt or release compute.

## Trust boundary

The host authenticates the principal, issues globally unique workspace,
request, reservation and park cycle IDs and supplies a monotonic clock. For a
conversation, `Run` is the conversation identifier. The same interface accepts a
workflow task. It stores opaque references and digests only. Keep gate answers,
transcripts, credentials, subscription state and actual effects with their owners.

Each queue operation assumes a consistent, authoritative view frozen across
the transaction. Callbacks run inside the journal lock and must never reenter
the queue. The host must also fence changes to the workspace at **every**
storage and delivery boundary. A local file lock cannot provide that guarantee.
Each optional host, gateway and provider capability needs a single current
authority, version 1 and affirmative guarantees for conditional close, prompt
admission, preservation, exact native sessions and durable receipt lookup.

The interface has no dependency on another plugin. An absent authority leaves
the opt-in path blocked. Existing standalone behavior is outside the package.
A passing test proves behavior with supplied facts only. It cannot certify a
live host, storage inventory, recovered session, service level or savings.

## From intent to capacity

1. `Create` initializes a private directory once. `Takeover` increments the
   admission leader epoch. It leaves the provider term, route and owner
   generations, consumer generation, cycle and observation revision intact.
2. `Enqueue` requires a ready action. Paused or gated work waits for a new
   authoritative check. A stopped turn requires a separately authorized prompt
   and complete quiet evidence. Terminal, canceled and safety-stopped work
   cannot restart from a notification. Retrying the identical request preserves
   eligibility and sequence. A changed action, revision or binding conflicts.
3. `Reserve` rechecks the pool and returns at most one new conditional
   reservation. A fresh request never enters restoration. A return requires
   explicit demand on a verified parked cycle with its original checkpoint,
   worktree and session. The caller must pass the exact `ReturnRequested`
   identity under the unbroken barrier. Only storage can restore, verify and
   bind one writer. `Demand` records uncontrolled activity and permanently
   invalidates the old cycle. A confirmed barrier gap also invalidates it.
4. `Reconcile` consumes authoritative evidence by reservation ID. For returns
   the complete storage receipt is the provision evidence and the grant. For
   fresh work this is internal capacity accounting only. A successful commit
   advances fairness once. Lost replies recover through `Status` by original
   identity and `Pending` by reservation. No handoff or grant is reissued.
5. `Ready` lists independently eligible intents in host submission order under
   a fresh authority check. Compatible siblings share a charge. An individual
   withdrawal leaves the others intact, including when the initiator leaves
   before confirmation. Expired uncommitted fresh charges close locally.
   Uncertain returns stay charged. This is a repeatable read. The host
   must independently validate each action, order sends, deduplicate effects
   and resolve missing destination receipts. The queue issues no execution
   rights. `Finish` requires separate evidence that the exact simulated
   occupancy ended. It cannot clear a pending return.

### Storage wire contract

An authenticated lookup for the exact operation supplies a JSON envelope.
The [synthetic receipt](../internal/shadowadmission/receipt_test.go)
defines the fields of `sandbox.restore.v1`. All keys are required exactly once.
IDs are opaque nonblank strings. Generations, term and revision are positive
integers up to 2^53 − 1. Key order is irrelevant.

| Lookup | Treatment |
| --- | --- |
| `{"status":"bound","receipt":…}` | Match all request fields and the current barrier, exact provider term and snapshot revision. Pin receipt and writer even if a hold intervenes. Recheck the identical receipt before reporting readiness. |
| `{"status":"absent"}` | Only valid when storage durably fenced this exact unbound operation against a later bind. Close the pending charge and retire the cycle. Never override a recorded bind. |
| `{"status":"unknown"}`, missing, malformed, conflicting or unavailable proof | Keep the reservation. No rebind, speculative retry, grant or fallback. Reconcile again only from authoritative evidence. |

The admission leader can change without altering a valid storage receipt.
Storage journal writes leave the request's term and revision unchanged. A
newer term or revision invalidates use of stale proof. If an operation may
have escaped, preserve the charge even after cancellation. A lost handoff
that never reached storage can remain blocked indefinitely without proof
of fenced absence.

## Fairness and resource accounting

A pool represents compatible topology. The tests use synthetic units,
attachment slots and new disk demand. Reattachment can need a slot with zero
new disk. The storage authority must verify the incremental requirement,
including any rebuild space, before admission. Preserve essential, mixed and
unknown data by default. Storage alone determines whether a dedicated cache
is isolated, inventoried and reproducible. Admission has no disposal policy.

`RecordDisk` matches a settled `sandbox.capacity-return.v1` record with the
approved operation and an independent, current pool inventory. Storage reports
zero usable credit. Admission verifies the exact claim, volume, workspace,
cycle, generations, term, barrier, checkpoint, plan, pool, class, authority
and topology. The report gives absolute byte limits inclusive of outstanding
shadow reservations. Credit is bounded by the settled provisioned return,
remaining pool ceiling, allocatable space, quota and backing availability.
The first positive credit consumes that operation. Partial credit is conservative.
A refresh cannot mint a second credit or reuse a claim under a new ID.

Pruned bytes in an existing claim provide no credit. Ending compute consumes
both the disk credit and the latest verified inventory allowance. Repeating
the same report cannot reset either. A newer inventory can verify remaining
headroom. Only a separate settled return supplies new credit. A missing, expired or unconfirmed budget
blocks positive disk demand. Skip requests waiting for disk before selecting a
winner so fitting work can proceed. Keep their original age.

Under the experimental policy from [#180](https://github.com/lerenn/paseo-kubernetes-sandboxes/pull/180),
rank by authorized priority plus one level per four wait ticks, capped at two.
Break ties within a class by age and provider sequence. Prefer returns until
fresh work waits eight ticks, then use oldest first. After two returns, prefer
fresh at equal rank. Pending returns count provisionally during selection.
Only committed decisions update the durable streak. Backfill until a feasible
winner waits eight ticks, then drain compute and attachments. Progress assumes
finite service, continuing eligibility, recurring fit and resolved reservations.
There is no bound on wait under permanent overload or missing evidence.

## Offline verification and limits

```sh
GOTOOLCHAIN=local GOPROXY=off go test -count=1 -race ./internal/shadowadmission
GOTOOLCHAIN=local GOPROXY=off go vet ./internal/shadowadmission
```

The journal serializes cooperating processes using a directory lock, a
checksummed snapshot, file sync, atomic rename and directory sync. Use an
isolated local filesystem with those semantics. Reopen after any uncertain
write and inspect the original IDs. Missing or corrupt state blocks recovery.
The checksum detects damage but cannot prevent malicious edits or rollback.
The journal rewrites its full history and retains tombstones indefinitely.
Distributed consensus, compaction, crash-safe external transactions and
production throughput remain outside this experiment.

The two-host test compares each selection with reversed candidate order and
reopens the ledger after 60 ticks. One fresh and one returning request arrive
each tick for 120 ticks. Every thirteenth sequence needs all four units.
Service takes two ticks. The five-unit head never fits. Every feasible arrival
from the first 40 ticks progresses while arrivals continue.

| Class | During arrivals | Total grants | p50 / p95 / max wait in ticks |
| --- | ---: | ---: | ---: |
| Fresh | 95 | 120 | 17 / 30 / 31 |
| Returning | 94 | 120 | 17 / 30 / 32 |
