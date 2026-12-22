# Choosing the Execution from another plugin or a script

The **Execution** dropdown of the New workspace screen is a thin client over one workspace metadata key. The
`workspace.create.before` hook reads it from the creation request on the daemon, so any caller that sets it gets the
same routing, whether it is the screen, another plugin (`api.workspaces.create({ …, metadata })`) or a script. No
client state is involved.

## Contract

A **pool** defines the execution environment for a **workspace**. Keep the metadata key
`kubernetes-sandbox.execution` and use `pool` to select the configuration. KubePools rejects
`profile` even when its value matches `pool`. For saved assignments, follow the
[migration instructions](naming.md#settings-and-saved-identifiers).

- For Kubernetes execution, supply exactly `connectionId`, `pool` and `privileged` in the execution object.
- For local execution, set the value to `"local"` if the host permits it.
- If you omit the key, the host uses its saved default. Without a default, the host uses local execution
  unless it requires a pool. In that case you must select a pool.
- Invalid metadata blocks workspace creation before the Gateway is queried.

## Finding valid values

Use the Gateway connection ID from **KubePools → Settings**. Select a pool authorized for that connection
in **New workspace → Execution**. Use its ID and exact boolean privilege setting. A display label such as
**Pod** can differ from the pool ID. Setting `privileged` to `true` cannot grant access.

For example, a Gateway connection with ID `standard` might offer the following two choices. Send one
metadata object per workspace.

**Standard workspace**

```json
{ "kubernetes-sandbox.execution": { "connectionId": "standard", "pool": "standard", "privileged": false } }
```

**Workspace using the privileged Docker pool**

```json
{ "kubernetes-sandbox.execution": { "connectionId": "standard", "pool": "docker", "privileged": true } }
```
