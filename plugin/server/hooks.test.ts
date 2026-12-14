import { test } from "node:test";
import assert from "node:assert/strict";
import { migrateSettings, settingsSchema } from "../shared/settings.js";
import { executionKey, withWorkspaceExecution } from "../shared/execution.js";
import { ControllerError, GatewayUnavailable, SandboxCapacityUnavailable } from "./controller.js";
import { clearEnsureSocket, setEnsureSocket } from "./launch.js";
import { wrapFor, type HookDeps } from "./hooks.js";
import type { RepoInfo } from "./repo.js";

const legacy = {
  controllerUrl: "https://controller.example.internal",
  tokenFile: "/var/lib/paseo/sandbox.token",
  caFile: "/var/lib/paseo/sandbox.crt",
  workspaces: [{ id: "w1", profile: "standard" }, { id: "w2", profile: "docker" }, { id: "pending" }],
};
const migrated = settingsSchema.parse(migrateSettings(legacy, 1));
const config = { ...migrated, connections: migrated.connections.map((connection) => ({ ...connection, gateway: true })) };

const deps: HookDeps = {
  configuration: async () => config,
  repo: async () => ({ root: "/wt/a", gitDir: "/repos/a/.git", git: { layout: "linked" as const, admin: "a" } }),
  ensure: async () => {},
  // Never read or write the developer's real provider files.
  syncCredentials: async () => {},
  credentialRevision: async () => "0".repeat(64),
};
const launch = { workspaceId: "w1", cwd: "/wt/a/sub", env: { FOO: "secret-value" } };

test("only opted-in launches are wrapped", async () => {
  assert.equal(await wrapFor(deps, { ...launch, workspaceId: "other" }), undefined);
  assert.equal(await wrapFor(deps, { ...launch, workspaceId: null }), undefined);
  await assert.rejects(wrapFor(deps, { ...launch, wrap: ["/other"] }), /conflicting wrapper/);
});

test("a slow repository check releases the launch without starting a sandbox later", async () => {
  let finishRepo!: (repo: RepoInfo) => void;
  const repo = new Promise<RepoInfo>((resolve) => { finishRepo = resolve; });
  let ensured = false;
  await assert.rejects(wrapFor({
    ...deps,
    startTimeoutMs: 20,
    repo: () => repo,
    ensure: async () => { ensured = true; },
  }, launch), /still checking the workspace repository/);
  finishRepo(await deps.repo!(launch.cwd));
  await repo;
  assert.equal(ensured, false);
});

test("the wrap uses shared paths and forwards only environment names", async () => {
  const wrap = await wrapFor({
    ...deps,
    ensure: async (settings, workspace, paths) => {
      assert.equal(settings.profile, "standard");
      assert.equal(workspace, "w1");
      assert.deepEqual(paths, { root: "/wt/a", gitDir: "/repos/a/.git", git: { layout: "linked", admin: "a" } });
    },
  }, launch);
  assert.deepEqual(wrap?.slice(0, 3), [process.execPath, "--input-type=module", "-e"]);
  assert.match(wrap?.[3] ?? "", /node:http2/);
  assert.deepEqual(wrap?.slice(4), [
    "--", "sandbox-exec", "--url", legacy.controllerUrl, "--connection-id", "standard", "--token-file", legacy.tokenFile, "--ca-file", legacy.caFile,
    "--workspace", "w1", "--profile", "standard", "--cwd", "/wt/a/sub", "--env", "FOO", "--",
  ]);
});

test("a launch sends the SSH file names its profile offers, and none when the profile doesn't", async () => {
  const seen: unknown[] = [];
  const ensure: HookDeps["ensure"] = async (_settings, _workspace, paths) => { seen.push(paths.ssh); };
  const sshFiles = async () => ["id_ed25519", "id_ed25519.pub", "known_hosts"];
  await wrapFor({ ...deps, ensure, sshFiles,
    profiles: async () => [{ id: "standard", label: "Pod", privileged: false, ssh: { path: ".ssh", hosts: ["github.com"] } }] }, launch);
  await wrapFor({ ...deps, ensure, sshFiles, profiles: async () => [{ id: "standard", label: "Pod", privileged: false }] }, launch);
  await wrapFor({ ...deps, ensure, sshFiles, profiles: async () => { throw new Error("Gateway down"); } }, launch);
  assert.deepEqual(seen, [["id_ed25519", "id_ed25519.pub", "known_hosts"], undefined, undefined]);
  // A refusal (such as a key others can read) fails the launch rather than starting without the setting.
  await assert.rejects(wrapFor({ ...deps, ensure, sshFiles: async () => { throw new Error("chmod 600"); },
    profiles: async () => [{ id: "standard", label: "Pod", privileged: false, ssh: { path: ".ssh", hosts: ["github.com"] } }] }, launch), /chmod 600/);
});

test("an opted-in launch fails closed on controller or repository errors", async () => {
  await assert.rejects(wrapFor({ ...deps, ensure: async () => { throw new Error("unavailable"); } }, launch), /could not start the sandbox/);
  await assert.rejects(wrapFor({ ...deps, repo: async () => { throw new Error("bad .git"); } }, launch), /could not read the workspace repository/);
});

test("launch shows sanitized Gateway admission guidance", async () => {
  const message = "Kubernetes rejected the sandbox pod request.";
  await assert.rejects(wrapFor({
    ...deps,
    ensure: async () => { throw new ControllerError(403, message); },
  }, launch), { message: `Kubernetes Sandbox could not start the sandbox: ${message}` });
});

test("launch preserves the previous controller's retryable refusal", async () => {
  const refusal = new GatewayUnavailable(503, "This workspace is still running a command on the previous controller. Retry shortly.", true);
  await assert.rejects(wrapFor({
    ...deps,
    ensure: async () => { throw refusal; },
  }, launch), (error) => error === refusal);
});

test("agent launches defer a controller handoff only when the launcher can finish provisioning", async () => {
  const refusal = new GatewayUnavailable(503, "Workspace handoff", true);
  const target = { ...deps, ensure: async () => { throw refusal; } };
  const agent = { ...launch, deferHandoff: true };
  await assert.rejects(wrapFor(target, agent), (error) => error === refusal);
  setEnsureSocket("/tmp/test-ensure.sock", "handoff-test");
  try {
    assert.ok((await wrapFor(target, agent))?.includes("--wait-for-handoff"));
    await assert.rejects(wrapFor(target, launch), (error) => error === refusal);
  } finally {
    clearEnsureSocket("handoff-test");
  }
});

test("a capacity-blocked launch defers only with a socket and rejects a changed route", async () => {
  const capacity = new SandboxCapacityUnavailable(503, "Stack Docker state storage is at capacity. Retry after a sandbox retires.");
  const target = { ...deps, ensure: async () => { throw capacity; } };
  await assert.rejects(wrapFor(target, launch), (error) => error === capacity);
  setEnsureSocket("/tmp/test-ensure.sock", "capacity-test", "/tmp/test-capacity.sock");
  try {
    assert.ok((await wrapFor(target, launch))?.includes("--wait-for-capacity"));
    await assert.rejects(wrapFor(target, {
      ...launch,
      expectedRoute: { connectionId: "different", url: "https://different.example/", profile: "anyshift-stack", privileged: true },
    }), /queued workspace execution route changed/);
  } finally {
    clearEnsureSocket("capacity-test");
  }
});

test("teardown reuses a ready sandbox without creating one", async () => {
  const teardown = { ...launch, reuseOnly: true };
  const reuse = { ...deps, ensure: async () => assert.fail("teardown tried to create a sandbox") };
  assert.equal(await wrapFor({ ...reuse, status: async () => null }, teardown), undefined);
  assert.ok(await wrapFor({
    ...reuse, status: async () => ({ ready: true, deleting: false, phase: "Running", profile: "standard" }),
  }, teardown));
});

test("each workspace launches with its saved profile and legacy opt-ins must choose one", async () => {
  await wrapFor({ ...deps, ensure: async (settings) => assert.equal(settings.profile, "docker") }, { ...launch, workspaceId: "w2" });
  await assert.rejects(wrapFor({
    ...deps,
  }, { ...launch, workspaceId: "pending" }), /Choose a profile/);
});


test("migration preserves the Standard connection and existing workspace selections", () => {
  const { workspaces, ...connection } = legacy;
  assert.deepEqual(migrated.connections, [{ ...connection, id: "standard", name: "Standard", gateway: false }]);
  assert.deepEqual(config.workspaces, workspaces.map((workspace) => ({ ...workspace, connectionId: "standard" })));
});

test("legacy assigned workspaces fail closed until Gateway migration", async () => {
  await assert.rejects(wrapFor({
    ...deps,
    configuration: async () => migrated,
    repo: async () => assert.fail("legacy routes must never be used"),
  }, launch), /Verify and save the Gateway/);
});

test("launches reject a privilege change under a saved profile ID", async () => {
  const pinned = settingsSchema.parse({
    ...config,
    workspaces: [{ id: "w1", connectionId: "standard", profile: "build", privileged: false }],
  });
  await assert.rejects(wrapFor({
    ...deps,
    configuration: async () => pinned,
    profiles: async () => [{ id: "build", label: "Build (privileged)", privileged: true }],
    ensure: async () => assert.fail("a changed privilege level must prevent provisioning"),
  }, launch), /privilege level changed/);
});

test("requiring profiles blocks unassigned launches while allowing recovery and maintenance", async () => {
  assert.equal(config.requireSandboxProfile, false);
  const required = { ...deps, configuration: async () => ({ ...config, requireSandboxProfile: true }) };
  const unassigned = { ...launch, workspaceId: "other" };
  await assert.rejects(wrapFor(required, unassigned), /Select an authorized profile/);
  await assert.rejects(wrapFor(required, { ...unassigned, wrap: ["/other"] }), /Select an authorized profile/);
  await assert.rejects(wrapFor(required, { ...launch, wrap: ["/other"] }), /conflicting wrapper/);
  assert.equal(await wrapFor(required, { ...unassigned, allowUnassigned: true }), undefined);
  assert.equal(await wrapFor(required, { ...unassigned, reuseOnly: true }), undefined);
  assert.equal(await wrapFor(required, { ...unassigned, workspaceId: null }), undefined);
});

test("required profiles recheck authorization and pin privilege even for legacy routes", async () => {
  const required = {
    ...deps,
    configuration: async () => ({ ...config, requireSandboxProfile: true }),
    profiles: async () => [{ id: "standard", label: "Standard", privileged: false }],
    ensure: async (settings: { privileged?: boolean }) => assert.equal(settings.privileged, false),
  };
  assert.ok(await wrapFor(required, launch));
  await assert.rejects(wrapFor({ ...required, profiles: async () => [] }, launch), /Select an authorized profile/);
  await assert.rejects(wrapFor({
    ...required,
    profiles: async () => [{ id: "docker", label: "Docker", privileged: true }],
  }, { ...launch, workspaceId: "w2" }), /Select an authorized profile/);
});

test("a new workspace's Execution choice routes setup before any settings assignment", async () => {
  const metadata = { [executionKey]: { connectionId: "standard", profile: "docker", privileged: true } };
  const configuration = async () => withWorkspaceExecution(config, [{ id: "created", metadata }]);
  const wrap = await wrapFor({
    ...deps, configuration,
    profiles: async () => [{ id: "docker", label: "Docker", privileged: true }],
    ensure: async (route, id) => {
      assert.equal(id, "created");
      assert.equal(route.profile, "docker");
      assert.equal(route.privileged, true);
    },
  }, { ...launch, workspaceId: "created" });
  assert.ok(wrap?.includes("docker"));
});

test("a route assigned after creation takes effect on the original workspace's next launch", async () => {
  const entries = [{ id: "created", metadata: { [executionKey]: "local" } }];
  const input = { ...launch, workspaceId: "created" };
  let saved = config;
  const retryDeps = {
    ...deps,
    configuration: async () => withWorkspaceExecution(saved, entries),
    profiles: async () => [{ id: "docker", label: "Docker", privileged: true }],
    ensure: async () => { throw new Error("Gateway unavailable"); },
  };
  assert.equal(await wrapFor(retryDeps, input), undefined);
  saved = { ...saved, workspaces: [...saved.workspaces, {
    id: "created", connectionId: "standard", profile: "docker", privileged: true,
  }] };
  await assert.rejects(wrapFor(retryDeps, input), /Gateway unavailable/);
});

test("launches send the workspace paths so a matching warm pod can be claimed", async () => {
  const calls: string[] = [];
  await wrapFor({
    ...deps,
    configuration: async () => ({ ...config, requireSandboxProfile: true }),
    profiles: async () => {
      calls.push("profiles");
      return [{ id: "standard", label: "Standard", privileged: false, warmPoolCount: 1 }];
    },
    ensure: async (_connection, _workspace, repo) => {
      calls.push("ensure");
      assert.equal(repo.root, "/wt/a");
    },
  }, launch);
  assert.deepEqual(calls, ["profiles", "ensure"]);
});

test("a launch sends the current provider revision so the controller never claims a stale warm pod", async () => {
  const seen: unknown[] = [];
  await wrapFor({
    ...deps,
    credentialRevision: async () => "c".repeat(64),
    ensure: async (_settings, _workspace, _paths, options) => { seen.push(options?.credentialRevision); },
  }, launch);
  // A revision that can't be computed still launches; the controller then uses its published inventory.
  await wrapFor({
    ...deps,
    credentialRevision: async () => { throw new Error("unreadable"); },
    ensure: async (_settings, _workspace, _paths, options) => { seen.push(options?.credentialRevision); },
  }, launch);
  assert.deepEqual(seen, ["c".repeat(64), undefined]);
});

test("launch logs correlate warm hits and misses and omit controller text", async () => {
  const logs: string[] = [];
  const identity = { launchId: "launch-example", reservationId: "reservation-example" };
  const tracked = { ...deps, identity, log: (message: string) => logs.push(message) };
  await wrapFor({ ...tracked,
    ensure: async (_connection, _workspace, _paths, options) => {
      const start = { cold: "the warm claim failed (https://user:token@private.example)\nSECRET=canary" };
      options?.onStart?.(start);
      return start;
    } }, launch);
  await wrapFor({ ...tracked, identity: { ...identity, launchId: "second-launch" },
    ensure: async () => ({ warm: true as const }) }, launch);
  const events = logs.map((line) => JSON.parse(line));
  assert.deepEqual(events.map(({ phase, outcome }) => [phase, outcome]),
    [["provision", "start"], ["warm-claim", "miss"], ["provision", "ready"],
      ["provision", "start"], ["warm-claim", "hit"], ["provision", "ready"]]);
  assert.ok(events.every(({ workspaceId, reservationId }) => workspaceId === launch.workspaceId && reservationId === identity.reservationId));
  assert.ok(events.slice(0, 3).every(({ launchId }) => launchId === identity.launchId));
  assert.ok(events.slice(3).every(({ launchId }) => launchId === "second-launch"));
  assert.equal(events[1].reason, "other");
  assert.ok(events[2].elapsedMs >= 0);
  assert.doesNotMatch(logs.join("\n"), /private\.example|canary|SECRET|user:token/);
});

test("a launch waits for workspace setup in its launcher, fails with it, and teardown never waits", async () => {
  const pending = async () => ({ stateFile: "/state/w1.json", timeoutSeconds: 25 });
  const wrap = await wrapFor({ ...deps, setup: pending }, launch);
  assert.deepEqual(wrap?.slice(wrap.indexOf("--cwd"), wrap.indexOf("--env")),
    ["--cwd", "/wt/a/sub", "--setup-state", "/state/w1.json", "--setup-timeout", "25"]);
  assert.ok(!(await wrapFor({ ...deps, setup: async () => undefined }, launch))?.includes("--setup-state"));
  await assert.rejects(wrapFor({ ...deps, setup: async () => { throw new Error("Workspace setup failed (exit 3)."); } }, launch),
    /Workspace setup failed \(exit 3\)/);
  const teardown = await wrapFor({ ...deps, setup: pending, status: async () => ({ ready: true, profile: "standard" }) as never },
    { ...launch, reuseOnly: true });
  assert.ok(teardown && !teardown.includes("--setup-state"));
});

test("agents are told when Git is read-mostly or a submodule was set up after their sandbox started", async () => {
  const linked = async () => ({ root: "/wt/a", gitDir: "/repos/a/.git",
    git: { layout: "linked" as const, admin: "a", submodules: [
      { module: "s0", admin: "a", checkout: "/wt/a/s0" }, { module: "s1", admin: "a", checkout: "/wt/a/s1" }] } });
  const ready = (gitSubmodules?: string[]) => async () => (gitSubmodules ? { gitSubmodules } : undefined);
  const notesFor = async (overrides: Partial<HookDeps>) => {
    const notes: string[] = [];
    await wrapFor({ ...deps, ...overrides }, { ...launch, notes });
    return notes;
  };
  assert.deepEqual(await notesFor({ repo: linked, ensure: ready(["s0", "s1"]) }), []);
  // An older controller doesn't report them: say nothing rather than guess.
  assert.deepEqual(await notesFor({ repo: linked, ensure: ready() }), []);
  const [late] = await notesFor({ repo: linked, ensure: ready(["s0"]) });
  assert.match(late!, /submodule s1 is read-only in this sandbox.*stop this workspace's sandbox.*relaunch/);
  const [standalone] = await notesFor({ repo: async () => ({ root: "/wt/a", gitDir: null, git: { layout: "standalone" as const } }) });
  assert.match(standalone!, /standalone checkout.*read-mostly/);
});

test("while setup runs the hook starts no pod, and right after setup a pod without its submodules is replaced", async () => {
  let ensured = 0;
  await wrapFor({ ...deps, ensure: async () => { ensured++; }, setup: async () => ({ stateFile: "/s", timeoutSeconds: 600 }) }, launch);
  assert.equal(ensured, 0, "the pod starts after setup, with the submodules it created");

  const repo = async () => ({ root: "/wt/a", gitDir: "/repos/a/.git",
    git: { layout: "linked" as const, admin: "a", submodules: [{ module: "s0", admin: "a", checkout: "/wt/a/s0" }] } });
  const pods: string[][] = [[], ["s0"]];
  const calls: string[] = [];
  const ensure = async () => {
    calls.push("ensure");
    return { warm: true as const, gitSubmodules: pods.shift()! };
  };
  const stop = async () => { calls.push("stop"); return {}; };
  const notes: string[] = [];
  await wrapFor({ ...deps, repo, ensure, stop, replaceStale: true }, { ...launch, notes });
  assert.deepEqual(calls, ["ensure", "stop", "ensure"]);
  assert.deepEqual(notes, []);
});

test("a launch that replaced a dead sandbox pod reports the failure", async () => {
  const restarts: unknown[] = [];
  const failure = { container: "main", reason: "OOMKilled", exitCode: 137, limit: "6Gi" };
  await wrapFor({ ...deps, restarted: (workspaceId, value) => restarts.push([workspaceId, value]),
    ensure: async () => ({ cold: "no warm pod was built for this checkout", replaced: failure }) }, launch);
  assert.deepEqual(restarts, [[launch.workspaceId, failure]]);
});

test("a launch refused because the replacement crashed again reports the kept crash", async () => {
  const kept: unknown[] = [];
  const failure = { container: "main", reason: "OOMKilled", exitCode: 137, limit: "6Gi" };
  await assert.rejects(wrapFor({ ...deps, crashKept: (workspaceId, value) => kept.push([workspaceId, value]),
    ensure: async () => { throw new ControllerError(409, "The sandbox crashed again (OOMKilled in main (limit 6Gi)) 2 min after it was restarted…", { failure }); } }, launch),
    /crashed again/);
  assert.deepEqual(kept, [[launch.workspaceId, { ...failure, replaced: false }]]);
});

test("only a launch the controller served clears a kept crash; one still waiting for setup does not", async () => {
  const served: string[] = [];
  await wrapFor({ ...deps, ensured: (id: string) => { served.push(id); }, setup: async () => ({ stateFile: "/s", timeoutSeconds: 600 }) }, launch);
  assert.equal(served.length, 0);
  await wrapFor({ ...deps, ensured: (id: string) => { served.push(id); }, ensure: async () => ({ warm: true as const }) }, launch);
  assert.equal(served.join(), String(launch.workspaceId));
});

test("an archive during provision prevents the launch from returning a wrapper", async () => {
  let archived = false;
  let finished = false;
  await assert.rejects(wrapFor({
    ...deps,
    beforeProvision: () => {
      if (archived) throw new Error("The workspace has been archived.");
    },
    provisioning: () => () => { finished = true; },
    ensure: async (_settings, _workspace, _paths, options) => {
      options?.beforeRequest?.();
      archived = true;
    },
  }, launch), /workspace has been archived/);
  assert.equal(finished, true);
});
