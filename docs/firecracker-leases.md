# Managed Firecracker guest expiry

The managed guest API accepts the existing sandbox-bound bearer credential. A launch with `X-Paseo-Firecracker-Lease: 1` starts a two-hour lease on its Job. GET returns `expiresAt` when leased. PATCH renews for two hours from the request and intentionally opts a legacy Job into expiry. It refuses renewal after expiry and returns a conflict if another mutation won the resource-version check.

The active controller rechecks the owner Pod UID, Job UID and resource version before deleting an expired Job. The expiry is stored on the Job, so it survives leadership changes. Unleased Jobs keep their lifetime behavior during upgrade. Explicit guest DELETE, sandbox Stop and workspace Archive retain their normal cleanup paths.

## Rollout verification

Grant Job list and patch to the Stack controller's namespace Role before pinning the new controller image. Anyshift Lab vendors its Role separately from the controller chart. Install the lease-aware Linux e2e client before expecting automatic expiry for new playgrounds. Keep existing interactive playgrounds running and leave their Jobs unleased until the owners explicitly opt in.

In an isolated test namespace or a separately approved live test using a free slot:

- Verify a foreign sandbox token cannot renew the Job and that GET shows expiry to its owner.
- Renew during leadership handoff and require the successor to observe the new timestamp. Race renewal against the expiry pass and verify that the version winner determines the result.
- Use a disposable guest and an intentionally short test expiry. Verify that the guest Job and worker Pod disappear, then launch a second disposable guest that needs the same device slot and verify it schedules. Repeat with explicit down, sandbox Stop and workspace Archive.
- Verify that an existing Job without a lease survives the controller upgrade. Keep that Job out of the expiry test.
