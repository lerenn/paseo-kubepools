# Choosing the Execution from another plugin or a script

The **Execution** dropdown of the New workspace screen is a thin client over one workspace metadata key. The
`workspace.create.before` hook reads it from the creation request on the daemon, so any caller that sets it gets the
same routing, whether it is the screen, another plugin (`api.workspaces.create({ …, metadata })`) or a script. No
client state is involved.

## Contract

Use `pool` for new metadata. Existing choices with `profile` are read as `pool`. If both fields are supplied, their values must agree.

- Key: `kubernetes-sandbox.execution`
- Value, one of:
  - `"local"`: run on the daemon (refused when the host requires a pool);
  - `{ "connectionId": "<gateway id>", "pool": "<pool id>", "privileged": <boolean> }`, no other key.
- Absent: the host's saved default Execution applies (or Local when none is saved).
- A bad value fails the workspace creation with `Invalid metadata "kubernetes-sandbox.execution": …`. An unknown
  Gateway or pool fails with the list of valid ones in the message.

## Finding valid values

- `connectionId`: the id of a connection in **KubePools → Settings** (the default Gateway is `standard`).
- `pool` and `privileged`: the pools that Gateway's credential may use, as the Execution dropdown shows them
  (the `docker` pool is the privileged "Pod + Docker" one). A wrong pair is refused with the valid list, so
  `{ "connectionId": "standard", "pool": "?", "privileged": false }` is a quick way to print them.

Example:

```json
{ "kubernetes-sandbox.execution": { "connectionId": "standard", "pool": "docker", "privileged": true } }
```
