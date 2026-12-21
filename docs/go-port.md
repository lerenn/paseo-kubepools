# Go port compatibility

The reference is the published v0.8.20 source at `99b142b2b33fa2395c16de7476dbdae7339a6952`. The root Go module keeps executable entry points under `cmd/` and private packages under `internal/`, including `internal/controller` and `internal/gateway`. The historical file paths below refer to the v0.8.20 tag. CI builds the pinned v0.8.19 source to exercise the forward migration and rollback against the Go image.

| Contract | Reference | Go implementation |
|---|---|---|
| Gateway policy | `controller/gateway.mjs` | Bearer credential hashing, alias-to-principal scoping and privilege boundaries. Verify URL canonicalization edge cases against Node's URL implementation before replacing it. |
| Gateway persistent routes | `controller/gateway.mjs` | Stable principal/workspace hashes, route record format and mode, temp-file sync, rename and directory sync. Requests serialize per workspace under a fenced leadership permit. |
| Gateway upstream | `controller/gateway.mjs`, `controller/sandbox-api.mjs`, `controller/tls.mjs` | HTTP/2 streaming transport with per-call client credentials and trust roots. JSON requests have a 12-second deadline and streaming response headers a 30-second deadline. Serving and client credentials use atomic projected Secret revisions. The wire code currently knows only API level 2, matching v0.8.20. |
| Gateway HTTP and stream handoff | `controller/gateway.mjs`, `controller/http-drain.mjs` | Handles discovery, mounts, warm pool, workspace lifecycle and exec. It releases mutation ownership after exec attachment and drains active streams on shutdown. |
| Shared Lease and storage fencing | `controller/{leadership-runtime,lease,fencing,retire-fenced,session-storage}.mjs` | Gateway and controller use Kubernetes Lease compare-and-swap updates and holder-Pod fencing. Controller drain records protect active workspace streams. Retirement of bound session writers on scheduled Pods checks kubelet termination evidence. |
| Backend controller | `controller/{server,exec,pod,policy,pool-mounts,warm-pool,crash,rolling-replacement,ssh}.mjs` | Handles pool discovery, Pod construction, exec framing, authorization, workspace ownership, warm reservation and claim, crash recovery, and ordered replacement. |
| Packaging | `controller/Dockerfile`, `controller/mcp-relay.mjs`, Helm chart | The scratch runtime packages Go binaries for the controller, Gateway, MCP relay, session bootstrap, and explicit fenced-writer recovery. Validate combined image behavior, admission and vCluster translation before release. |

Before releasing, exercise mixed Go/Node Gateway and backend combinations under the existing wire protocol. Add end-to-end coverage for a live HTTP/2 exec during controller and Gateway takeover, the same route PVC across versions, credential rotation, stale-holder rejection, and serialized idle workspace replacement. Rehearse rolling rollback while retaining the original session and route state. A Go release changes the image identity and needs the corresponding site policy review and rollout validation.

## Admission during the first Go upgrade

The pre-upgrade session bootstrap uses `/paseo-session-bootstrap`. The old
release's admission policy admits the old shell command only. Helm runs
pre-upgrade hooks before it updates normal resources.

After all old writers have stopped, stage the target release's exact
session-claim policy and binding before running its Helm upgrade hook.
Validate that the target Job-shaped Pod is admitted for the Job controller
and that a different command is denied. Where there are both host and guest
admission policies, stage the reviewed host changes first, then the guest
changes. Rollback uses the same ordering for the target legacy policies and
rollback Job shape.

## Disposable mixed-runtime rehearsal

Build the candidate runtime image from the repository root:

```sh
docker build -t paseo-controller:go .
```

Load the candidate, a v0.8.20 Node reference Gateway image, the workspace image,
and a separate Node.js TLS fixture image into the disposable kind cluster.
The reference Gateway chart must be from the same v0.8.20 release. Keep the
route claim, Gateway identity and routing configuration unchanged during
the mixed-runtime rehearsal.

```sh
E2E_NAMESPACE=go-gateway-parity \
E2E_NODE_GATEWAY_CHART=/path/to/v0.8.20/charts/paseo-sandboxes \
E2E_NODE_GATEWAY_IMAGE=paseo-controller:v0.8.20 \
E2E_FIXTURE_IMAGE=node:22-bookworm-slim \
node .github/scripts/e2e-rolling-handoff.mjs \
  /path/to/disposable-kind.kubeconfig kind-control-plane paseo-controller:go
```

The test rolls the Gateway from Node to Go and back against the candidate backend.
It verifies Lease handoff with an in-flight mutation, shared route ownership,
active HTTP/2 streaming across both runtime switches, transcript persistence,
and a separate chart-managed Gateway claim rehearsal. The kind storage fixture
uses local hostPath and does not verify multi-node CSI behavior or production
admission.

For cleanup, scale the Gateway and controller Deployments to zero and wait for
their Pods to stop before uninstalling their Helm releases. The retiring
processes still need their service-account tokens and Lease RBAC to release
leadership. Remove only the disposable namespace, its retained claims and
volumes, and its own admission policy resources after shutdown.
