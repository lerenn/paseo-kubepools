# Shadow storage and restoration

This Linux experiment only accepts isolated synthetic fixtures. It has no controller hook, plugin dependency, network client, scheduler, deletion path or command dispatcher. It never parks a real workspace. **No live sandbox or capacity saving is certified.**

Run with a local Go toolchain, Git and race detector support. The large logical fixtures use sparse files on a private temporary directory in Linux shared memory.

```sh
GOPROXY=off GOTOOLCHAIN=local go test -race -count=1 ./internal/shadowstorage
```

## Boundaries

- The caller owns a fresh private directory for exactly one workspace. All leaders open that same root. The fixture supplies a `source` directory with one directory per physical volume, plus independent content-addressed synthetic inputs in `materials` when needed. See [fixture construction](../internal/shadowstorage/fixture_test.go). Never point the experiment at a checkout, session store or mounted workload.
- A hypothetical host supplies an authenticated atomic snapshot, a monotonic clock and an exclusive barrier spanning all opens, sends, commands, shared writers and background users. The host must serialize observations with transitions, invalidate on gaps and keep work blocked on any error or lock contention. It owns decision records, pending actions, subscriptions and prior effects. No prompts or decisions go in receipts.
- A stopped turn requires settlement, including its children. Idle, stopped, gated and paused labels alone grant nothing. Expired capabilities, unresolved pod identity, live or unknown processes, terminal work, cancellation, safety holds and session fallback veto the operation. Only a new authorized, runnable request with cleared holds can return.
- The model requires a trusted local filesystem supporting advisory locks, atomic rename and file and directory sync. The journal includes a checksum to detect accidental corruption. It assumes a non-rollback authority and private, stable paths without concurrent out-of-band mutation. It provides no distributed lock, independent authorization service or proof of a real session reopening.

## Durable sequence

1. Initialize once. Seal a fresh cycle with a stable owner generation, route generation, barrier and original native identity. A prior cycle needs its settled binding. Preserve the previous record and use a new barrier. The provider leadership term is independent.
2. Copy and verify all volume trees. Pin identities, physical volume IDs, mount mappings, modes, links, contents, Git state, original transcript and session format. The experiment rejects unsupported objects, hard links and absolute, dangling, looping or cross-volume links. Its supported metadata excludes extended attributes, ACLs and ownership remapping. The named Git overlay fixtures require durable direct backing. An unproved pod-owned cache or emptyDir always vetoes parking.
3. Publish a fresh observation before retirement intent and a separate one before parking. Confirm the original writer stopped, the session retired, the old pod is gone, no replacement appeared and every claim detached with retention proved. No operation here performs those effects. A barrier break or uncontrolled demand permanently invalidates the cycle, even after resealing.
4. If the sealed plan selects any rebuild, materialize its cold copy and settle any dedicated claim return before publishing a reservation. An early reservation holds the cycle for reconciliation. Check the original authoritative snapshot again on return. A conditional capacity reservation names the candidate, request, immutable action and original session. It creates no writer.
5. Persist the build claim before reconstructing a private candidate. Compare it to the full checkpoint before marking it verified and again before binding. An interrupted or failed build holds for explicit reconciliation. Unpublished copies confer no rights. Only the atomic binding commit identifies a writer. Losing the response requires lookup. No step delivers a continuation.

## Storage policy

Default to preservation. Pin the plan to the cycle, checkpoint and original observation. A missing input or incomplete proof before selection leaves the claim intact. Losing required evidence after selection blocks the transition. Verify availability, exact hashes, authority and expiry again at the boundaries.

| Fixture | Permitted simulation |
| --- | --- |
| Dedicated Go build cache | Only an exhaustive isolated cache with pinned source, dependencies, toolchain, platform, recipe, tested output and approved successor can qualify. A single unknown member retains the entire claim. |
| Runtime claim containing only reproducible artifacts | Require complete reference and lease evidence, all platform and layer digests and an isolated cold reconstruction. Only verified regular objects in the explicit cache and image directories can be omitted from the cold view. The 64 GiB claim stays. |
| Mixed or unknown runtime claim | Preserve the complete claim, including any otherwise reproducible files. Local-only images, writable snapshots, databases, user volumes, foreign users and unclassified state rule out pruning. |
| All other data | Preserve the exact data and identities. Block on unsafe retention or unknown mappings. |

The synthetic builder validates independent immutable inputs and deterministically generates fixture bytes with optional sparse padding. It runs no build scripts and contacts no registry. The original, full checkpoint and cold copy coexist. A separately attested replacement cache must match the pinned identity, class, access, size, owner and mount. Reconstruction must reproduce the verified output and untouched protected data. The tests exercise logical size and failure behavior only.

## Two separate results

[Restoration v1](../internal/shadowstorage/testdata/receipt-v1.json) is the sole source of binding identity. Use the same receipt for provision and grant. Match all fields including cycle, request, reservation, checkpoint, subject, provider term and observation revision. Binding writes never advance the request's term or revision.

| Lookup status | Interpretation |
| --- | --- |
| `bound` with `receipt` | Exact verified durable result for the current request. Capacity only. The caller still checks its own authorization. |
| `absent` | An explicit durable tombstone prevents this unbound operation ever succeeding. |
| `unknown` | Missing, unavailable, stale, open, contradictory or invalidated evidence. Hold the reservation and reconcile. Never rebind or resend based on uncertainty. |

[Capacity return v1](../internal/shadowstorage/testdata/capacity-return-v1.json) is separate. Logical bytes pruned within a retained claim give zero provisioned return. Eligibility for an 8 GiB return gives zero credit. A distinct simulated storage authority must confirm the same operation, original claim and volume, generations, term, topology, class, pool and settled finalizers. Progress reads back that historical record after restart. A duplicate cannot create another settlement.

Storage always reports zero usable credit. Admission must validate current authority and fit, deduplicate once per operation and claim, and separately account for provisioning the successor. Physical backing bytes, live provisioned return, usable headroom, compute reclaimed and net savings are unmeasured. No real data is removed or capacity reallocated.
