# Offline sandbox preservation assessment

**Keep compute resident. Zero pods are certified.** The three sanitized Stack cases all
fail on the pod-owned 8 GiB Go cache alone. A Bound claim, a Ready pod, low CPU
use or silence on an exec stream cannot establish safe retirement. An absent pod
and an unresolved replacement mapping are also excluded. No savings or live
readiness can be inferred.

Run from the repository root with a local Go toolchain and race detector support.

```sh
GOTOOLCHAIN=local GOPROXY=off go test -race -count=1 -v ./internal/preservation
```

[Assess](../internal/preservation/assessment.go) reads only its arguments. It emits
a stable report of the freshness, decision and reason for each required or supplied
entry. The [fixtures](../internal/preservation/assessment_test.go) contain invented
identities and digests. The [protocol](../internal/preservation/protocol_test.go)
exists only in tests. No runtime imports this package. There is no collector, API,
lifecycle action, admission scheduler or dependency on a workflow consumer.

## Why this controller branch matters

Plugin main at `b26e1c9` routes explicit stop and archive through
[`stopWithLog`](https://github.com/lerenn/paseo-kubernetes-sandboxes/blob/b26e1c9916cbc616f23759d6eefb333c615152a4/plugin/index.server.ts#L562).
The Stack controller at `e2777e4` has different storage behavior. Its
[Stop](../internal/controller/controller.go) can mark a claim for
[teardown across restarts](../internal/controller/docker_state.go). The
[idle sweep](../internal/controller/sweep.go) omits that intent but still
removes pod-local state. Neither path is used here.

| Supplied storage shape | Evidence required before any return |
| --- | --- |
| 200 GiB shared home including worktree and repository | Original claim and physical volume, durable subpaths and exclusion of every other writer, including daemon scripts and shared Git refs |
| 5 GiB sessions | Same claim, original native session and format, transcript, flushed [slot](../internal/sessionstorage/storage.go) and [old writer retirement](../internal/controller/writers.go) |
| 64 GiB Stack Docker state | Original single-pod claim with verified ownership, no teardown and both Docker and containerd subpaths preserved |
| 8 GiB [Go cache](../internal/podspec/go_cache.go) | Currently pod-owned and ephemeral. A separately proven durable lifecycle retaining its contents is required |
| Other [volumes and mounts](../internal/podspec/build.go) | Reject unknown storage, writable layers and overlays including Git logs, worktree administration, submodule logs, sockets, guest and [direct exec](../internal/controller/direct_exec.go) storage |

## Interpreting a report

The caller supplies an independent current `Cut` with the workspace, owner,
generation, route revision, profile, pod UID, leadership epoch and observation
revision. Every item must refer to that exact cut. The source must invalidate it on
expiry, gaps, new demand, handoffs or any state change. Equality models freshness
under that assumption. This library supplies no clock, authentication or live
proof of completeness.

Only two hypothetical, fully enumerated layouts can pass. Standard has the shared
home and session claims. Stack also requires durable, single-pod runtime and cache
claims. The positive fixtures assume direct, disjoint mounts and no ephemeral
overlays. These are conservative test constraints. Neither describes a certified
deployment. A category marked quiet must cover **all** instances, including
detached processes, services, terminals, forwards, guests and shared writers.
Unknown or incomplete evidence vetoes the simulation. Checkpoint digests stand
for protected evidence, including verified empty sets. Never supply credentials,
transcripts, process arguments or file contents.

## Single-writer experiment

1. Seal host admission. Verify the pod, authorization, drained users, flushed
   storage, restorable session and Git checkpoint. Repeat the check before
   committing retirement intent. Keep the original writer fenced.
2. Require fresh proof of pod disappearance, writer shutdown, session retirement
   and detachment of every original volume from that pod. Only then mark the
   workspace parked with no writer.
3. An explicit return request must present fresh authority, exclusive binding
   and the same detach evidence. Reserve one new pod identity without a writer.
4. Compare the original volume identities and contents, mounts, session and full
   dirty state twice, including immediately before binding. Ready ends the
   experiment. No session creation, continuation dispatch or work replay occurs.

[Recovery tests](../internal/preservation/recovery_test.go) serialize the fake
record and replace the leader at each boundary. They drop replies, redeliver
events, race requests and change evidence. Late demand or loss of the host
barrier blocks the old cycle, retaining its last record for reconciliation.
The fake assumes the host serializes every barrier change with the journal.
Once lost, continuity stays false through restarts and resealing, even with no
reported demand. A new cycle would require independent reconciliation.
A mutex models an authoritative atomic transaction covering the effect and
receipt. JSON round trips model restart from that committed record. Neither
proves crash durability or atomicity across external systems.

Live use remains blocked on durable cache and overlay preservation, authoritative
inventory and writer fencing, host admission across every user and prompt, and
recoverable, idempotent effects with verified restoration. The experiment grants
no authority to retire or restore compute.
