import { strict as assert } from "node:assert";
import { execFileSync } from "node:child_process";
import * as fs from "node:fs/promises";
import { mkdir, mkdtemp, readFile, realpath, rename, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test, type TestContext } from "node:test";
import { executionKey } from "../shared/execution.js";
import { settingsSchema } from "../shared/settings.js";
import { createFileClaims, createFileTargets, registeredProject } from "./files-only.js";
import { createReservationStore } from "./prepared-worktree.js";
import { createWarmPlanner } from "./warm-pool.js";
import { prepareWorkspaceCreation } from "./workspace-creation.js";

const projectId = "project";
const ref = "refs/remotes/origin/main";
const connectionId = "demo";
const connection = { id: connectionId, name: "Demo", gateway: true, controllerUrl: "https://gateway.test", tokenFile: "/token" };
const target = { projectId, connectionId, pool: "first", ref, mode: "files-only" };
const git = (repo: string, ...args: string[]) => execFileSync("git", ["-C", repo, "-c", "user.name=Test",
  "-c", "user.email=test@example.test", ...args], { encoding: "utf8", stdio: "pipe" }).trim();

test("files-only targets are opt-in, explicit, bounded and unique per connection and pool", () => {
  assert.equal(settingsSchema.parse({}).warmTargets, undefined);
  const parse = (warmTargets: unknown[]) => settingsSchema.safeParse({ connections: [connection], warmTargets }).success;
  assert.ok(parse([target]));
  assert.ok(!parse([target, { ...target, projectId: "other" }]));
  for (const change of [{ ref: "main" }, { ref: "refs/remotes/origin/../x" }, { connectionId: "unknown" },
    { repo: "/tmp" }, { mode: "pod" }, { projectId: "" }]) assert.ok(!parse([{ ...target, ...change }]));
  assert.ok(!parse(Array.from({ length: 21 }, (_, i) => ({ ...target, pool: "pool-" + i }))));
});

async function fixture(t: TestContext) {
  const root = await mkdtemp(join(await realpath(tmpdir()), "files-only-"));
  const repo = join(root, "repo");
  const worktrees = join(root, "worktrees");
  const stateDirectory = join(worktrees, ".sandbox-reservations");
  t.after(() => rm(root, { force: true, recursive: true }));
  await mkdir(repo);
  git(repo, "init", "-qb", "main");
  git(repo, "remote", "add", "origin", "git@example.test:demo/repo");
  await writeFile(join(repo, "README"), "first");
  git(repo, "add", "README");
  git(repo, "commit", "-qm", "first");
  git(repo, "update-ref", ref, "HEAD");
  const config = settingsSchema.parse({ connections: [connection], warmTargets: [target, { ...target, pool: "second" }],
    worktreeSetup: [{ repository: repo, command: ["true"] }] });
  const configuration = async () => config;
  const grants = [{ id: "first", label: "One", privileged: false }, { id: "second", label: "Two", privileged: true }];
  const discover = async () => grants;
  const projects = [{ projectId, projectKind: "git", projectRootPath: repo }];
  const targets = createFileTargets({ configuration, discover, projects: async () => projects });
  const slots = (await targets.resolve(config))!;
  const calls = { publish: 0 };
  const make = async () => {
    const store = createReservationStore(worktrees, { warmSetup: targets.policy, verifyOrigin: async () => "main" });
    await store.load();
    const planner = createWarmPlanner({ configuration, store, stateDirectory, discover, files: targets.resolve,
      fetcher: false, publish: async () => { calls.publish++; throw new Error("unexpected publication"); },
      syncCredentials: async () => {} });
    return { store, planner };
  };
  const request = (branch: string) => ({ kind: "branch-off" as const, repoRoot: repo, sourceCheckout: repo,
    baseRef: ref, branch, slug: branch, path: join(root, branch), untrusted: false });
  const { store, planner } = await make();
  return { repo, config, grants, discover, slots, calls, make, projects, targets, request, store, planner, stateDirectory };
}

test("no use, draft, activity or Pod is required, even across restart and expiry", async t => {
  const f = await fixture(t);
  const { store, planner, slots, calls } = f;
  let now = Date.now();
  t.mock.method(Date, "now", () => now);
  await planner.reconcileNow();
  await planner.reconcileNow();
  const before = store.list();
  assert.equal(before.length, 2);
  assert.ok(before.every(r => /^files-[0-9a-f]{32}$/.test(r.id) && r.phase === "ready"));
  assert.deepEqual(planner.preparations(), []);
  await planner.stop();
  now += 8 * 86400_000;
  const next = await f.make();
  await next.planner.reconcileNow();
  assert.deepEqual(next.store.list().map(r => r.id).sort(), before.map(r => r.id).sort());
  await assert.rejects(stat(join(f.stateDirectory, "targets.json")), { code: "ENOENT" });
  const [a, b] = slots;
  const request = f.request("feature");
  const entry = before.find(r => r.files === a.files)!;
  const inode = (await stat(entry.path)).ino;
  assert.equal(await next.store.claim(request, a.pool), undefined);
  assert.equal(await next.store.claim(request, b.pool, undefined, a.files), undefined);
  assert.equal(await next.store.claim({ ...request, untrusted: true }, a.pool, undefined, a.files), undefined);
  const results = await Promise.all(["first-branch", "second-branch"].map(branch =>
    next.store.claim(f.request(branch), a.pool, undefined, a.files)));
  assert.equal(results.filter(Boolean).length, 1);
  assert.equal(results.find(Boolean)?.path, entry.path);
  assert.equal((await stat(entry.path)).ino, inode);
  await next.planner.reconcileNow();
  assert.equal(next.store.list().filter(r => r.phase === "ready").length, 2);
  assert.ok(next.store.list().find(r => r.files === b.files && r.id === before[1].id));
  f.config.warmTargets = [];
  await next.planner.reconcileNow();
  assert.equal(next.store.list().filter(r => r.phase === "ready").length, 0);
  assert.equal(await readFile(join(entry.path, "README"), "utf8"), "first");
  assert.equal(calls.publish, 0);
  await next.planner.stop();
});

test("API-first branch-off uses only its one-shot authorized creation, never a draft or local choice", async t => {
  const { config, repo, request, discover, slots } = await fixture(t);
  const claims = createFileClaims();
  const input = (index: number, branchName?: string) => ({
    source: { kind: "worktree" as const, projectId, action: "branch-off" as const, branchName },
    metadata: { [executionKey]: { connectionId, pool: slots[index].pool.profile, privileged: index === 1 } },
  });
  const auto = (await prepareWorkspaceCreation(config, input(0), discover))!;
  const created = claims.remember(config, auto, repo)!;
  assert.equal(created.source.kind, "worktree");
  const slug = created.source.worktreeSlug!;
  assert.equal(claims.take(request(slug))?.files, slots[0].files);
  assert.equal(claims.take(request(slug)), undefined);
  for (const [i, name] of ["alpha", "beta"].entries()) claims.remember(config, input(i, name), repo);
  assert.equal(claims.take(request("beta"))?.files, slots[1].files);
  assert.equal(claims.take(request("alpha"))?.files, slots[0].files);
  claims.remember(config, input(0, "collision"), repo);
  claims.remember(config, input(1, "collision"), repo);
  assert.equal(claims.take(request("collision")), undefined);
  claims.remember(config, { ...input(0, "local"), metadata: { [executionKey]: "local" } }, repo);
  assert.equal(claims.take(request("local")), undefined);
  claims.remember(config, input(0, "local"), repo);
  assert.equal(claims.take(request("local")), undefined);
  const project = { projectId, projectKind: "git", projectRootPath: repo };
  assert.equal(registeredProject([project], undefined, repo), project);
  assert.equal(registeredProject([project, project], undefined, repo), undefined);
  assert.equal(registeredProject([project], "missing", repo), undefined);
  const byPath = input(0, "api-cwd");
  claims.remember(config, { ...byPath, source: { ...byPath.source, projectId: undefined, cwd: repo } }, repo, projectId);
  assert.equal(claims.take(request("api-cwd"))?.files, slots[0].files);
  claims.remember(config, input(0, "wrong-ref"), repo);
  assert.equal(claims.take({ ...request("wrong-ref"), baseRef: "refs/heads/main" }), undefined);
});

test("ref movement, missing grants, changed setup and removed projects fail closed", async t => {
  const f = await fixture(t);
  const { store, repo, slots: [slot], planner, config, grants } = f;
  await planner.reconcileNow();
  const path = store.list()[0].path;
  const attempt = () => store.claim(f.request("refused"), slot.pool, undefined, slot.files);
  grants[0].privileged = true;
  assert.equal(await attempt(), undefined);
  grants[0].privileged = false;
  config.worktreeSetup[0].command = ["false"];
  assert.equal(await attempt(), undefined);
  config.worktreeSetup[0].command = ["true"];
  const project = f.projects.pop()!;
  assert.equal(await attempt(), undefined);
  f.projects.push(project);
  git(repo, "commit", "--allow-empty", "-qm", "advance");
  git(repo, "update-ref", ref, "HEAD");
  assert.equal(await attempt(), undefined);
  await planner.reconcileNow();
  await assert.rejects(stat(path), { code: "ENOENT" });
  assert.equal(store.list().find(r => r.files === slot.files)?.commit, git(repo, "rev-parse", ref));
  grants.length = 0;
  await planner.reconcileNow();
  assert.equal(store.list().length, 0);
  assert.equal(f.calls.publish, 0);
  await planner.stop();
});

test("a dirty checkout or interrupted claim never authorizes removal of assigned work", async t => {
  const { slots: [slot], store, planner, make, stateDirectory } = await fixture(t);
  await planner.reconcileNow();
  await planner.reconcileNow();
  await planner.stop();
  const [a, b] = store.list();
  await writeFile(join(a.path, "README"), "edited");
  const path = join(stateDirectory, b.id + ".json");
  await writeFile(path, JSON.stringify({ ...b, phase: "claiming" }));
  await rename(join(b.commonDir, "paseo-sandbox-reserved", b.id), join(b.commonDir, "worktrees", b.id));
  git(b.path, "switch", "-qc", "assigned");
  const next = await make();
  assert.equal(next.store.list().find(r => r.id === b.id)?.phase, "claimed");
  assert.equal(await next.store.claim({ kind: "branch-off", sourceCheckout: a.repo, repoRoot: a.repo,
    baseRef: ref, branch: "unsafe", slug: "unsafe", path: a.path, untrusted: false }, slot.pool, undefined, slot.files), undefined);
  await next.planner.reconcileNow();
  assert.equal(await readFile(join(a.path, "README"), "utf8"), "edited");
  assert.equal(git(b.path, "branch", "--show-current"), "assigned");
  await next.planner.stop();
});

test("fixed and automatic Pod targets cannot supply files-only capacity", async t => {
  const { config, targets, grants, planner, store, calls } = await fixture(t);
  Object.assign(grants[0], { warmPoolCount: 1 });
  Object.assign(grants[1], { warmPoolSizing: { min: 1, max: 2 } });
  assert.deepEqual(await targets.resolve(config), []);
  await planner.reconcileNow();
  assert.deepEqual(store.list(), []);
  assert.equal(calls.publish, 0);
  await planner.stop();
});

test("a stale reader cannot adopt, retire or rewrite an already claimed checkout", async t => {
  const { planner, store, make, slots: [slot], request, stateDirectory } = await fixture(t);
  await planner.reconcileNow();
  await planner.stop();
  const stale = await make();
  const [r] = store.list();
  assert.equal((await store.claim(request("winner"), slot.pool, undefined, slot.files))?.path, r.path);
  const record = join(stateDirectory, r.id + ".json");
  const claimed = await readFile(record, "utf8");
  assert.equal(JSON.parse(claimed).phase, "claimed");
  assert.equal(await stale.store.claim(request("loser"), slot.pool, undefined, slot.files), undefined);
  await stale.store.retire(r.id);
  assert.equal(await readFile(record, "utf8"), claimed);
  assert.equal(git(r.path, "branch", "--show-current"), "winner");
  await stale.planner.stop();
});

test("no projects API or failed discovery suspends files-only reconciliation and claims", async t => {
  const { config, planner, store, request, slots: [slot], projects, stateDirectory, discover } = await fixture(t);
  await planner.reconcileNow();
  await planner.stop();
  const [r] = store.list();
  const configuration = async () => config;
  let attached = false;
  const targets = createFileTargets({ configuration, projects: async () => attached ? projects : undefined,
    discover: async () => { throw new Error("offline"); } });
  const resumed = createReservationStore(join(stateDirectory, ".."), { warmSetup: targets.policy });
  await resumed.load();
  const next = createWarmPlanner({ configuration, store: resumed, stateDirectory, discover,
    files: targets.resolve, fetcher: false, syncCredentials: async () => {} });
  for (attached of [false, true]) {
    await next.reconcileNow();
    assert.equal(await resumed.claim(request("unknown"), slot.pool, undefined, slot.files), undefined);
    assert.deepEqual(resumed.list().map(item => item.id), [r.id]);
    assert.equal(await readFile(join(r.path, "README"), "utf8"), "first");
  }
  await next.stop();
});

async function spare(t: TestContext) {
  const f = await fixture(t);
  f.config.warmTargets!.length = 1;
  await f.planner.reconcileNow();
  await f.planner.stop();
  const [r] = f.store.list();
  assert.equal(r.phase, "ready");
  return { ...f, r, record: join(f.stateDirectory, r.id + ".json"),
    parked: join(r.commonDir, "paseo-sandbox-reserved", r.id), admin: join(r.commonDir, "worktrees", r.id) };
}

test("refusal and retirement preserve hidden edits and their journal across restarts", async t => {
  for (const action of ["claim", "retire", "recovery"]) {
    const { r, record, store, make, parked, admin, request, slots: [slot] } = await spare(t);
    const file = join(r.path, "README");
    const inode = (await stat(file)).ino;
    const run = (...args: string[]) => git(r.repo, "--git-dir", parked, "--work-tree", r.path, ...args);
    run("update-index", "--skip-worktree", "README");
    await writeFile(file, "preserve this edit");
    assert.equal(run("status", "--porcelain"), "");
    if (action === "claim") assert.equal(await store.claim(request("unsafe"), slot.pool, undefined, slot.files), undefined);
    if (action === "retire") await store.retire(r.id);
    if (action === "recovery") await rename(parked, admin);
    const next = await make();
    await next.planner.reconcileNow();
    await next.store.retire(r.id);
    await next.planner.stop();
    assert.equal((await stat(file)).ino, inode);
    assert.equal(await readFile(file, "utf8"), "preserve this edit");
    assert.equal(JSON.parse(await readFile(record, "utf8")).phase, "retained");
    assert.deepEqual(next.store.list().map(item => item.id), [r.id]);
  }
});

test("recovery before and after the admin move is idempotent and refills once after assignment", async t => {
  for (const cut of ["before-move", "after-move", "old-ready", "after-branch"]) {
    const { r, record, parked, admin, make, request, slots: [slot], calls } = await spare(t);
    const originalInode = (await stat(r.path)).ino;
    if (cut !== "old-ready") await writeFile(record, JSON.stringify({ ...r, phase: "claiming" }));
    if (cut !== "before-move") await rename(parked, admin);
    if (cut === "after-branch") {
      git(r.path, "switch", "-qc", "assigned");
      await writeFile(join(r.path, "README"), "user work");
    }
    const first = await make();
    await first.planner.reconcileNow();
    await first.planner.stop();
    const second = await make();
    await second.planner.reconcileNow();
    assert.deepEqual(second.store.list().map(x => x.id).sort(), first.store.list().map(x => x.id).sort());
    assert.equal(second.store.list().filter(x => x.phase === "ready").length, 1);
    const assigned = cut === "after-branch" ? r : second.store.list().find(x => x.phase === "ready")!;
    const inode = (await stat(assigned.path)).ino;
    if (cut !== "after-move") assert.equal(inode, originalInode);
    if (cut !== "after-branch") {
      const result = await second.store.claim(request("assigned"), slot.pool, undefined, slot.files);
      assert.equal(result?.path, assigned.path);
      await writeFile(join(assigned.path, "README"), "user work");
    }
    await second.planner.reconcileNow();
    await second.planner.stop();
    const third = await make();
    await third.planner.reconcileNow();
    await third.planner.stop();
    const ready = third.store.list().filter(x => x.phase === "ready");
    assert.equal(ready.length, 1);
    assert.notEqual(ready[0].id, assigned.id);
    assert.equal((await stat(assigned.path)).ino, inode);
    assert.equal(git(assigned.path, "branch", "--show-current"), "assigned");
    assert.equal(await readFile(join(assigned.path, "README"), "utf8"), "user work");
    assert.equal(third.store.list().find(x => x.id === assigned.id)?.phase, "claimed");
    assert.equal(calls.publish, 0);
  }
});

test("early refill and concurrent requests cannot outrun recovery or duplicate one binding", async t => {
  const f = await spare(t);
  const reopened = createReservationStore(join(f.stateDirectory, ".."), { warmSetup: f.targets.policy, verifyOrigin: async () => "main" });
  let release!: () => void;
  const barrier = new Promise<void>(resolve => { release = resolve; });
  let discoveries = 0;
  let publishes = 0;
  const planner = createWarmPlanner({
    store: { ...reopened, async load() { await barrier; await reopened.load(); } },
    stateDirectory: f.stateDirectory, configuration: async () => f.config, files: f.targets.resolve,
    fetcher: false, discover: async () => { discoveries++; return f.grants; },
    publish: async () => { publishes++; }, syncCredentials: async () => {},
  });
  const start = planner.start();
  planner.replenish();
  const pass = planner.reconcileNow();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(discoveries, 0);
  release();
  await Promise.all([start, pass]);
  await planner.reconcileNow();
  assert.deepEqual(reopened.list().map(r => r.id), [f.r.id]);
  await planner.stop();
  await reopened.retire(f.r.id);
  const prepare = () => reopened.prepare(projectId, f.repo, ref, f.slots[0].pool, f.slots[0].files);
  const concurrent = await Promise.all([prepare(), prepare()]);
  assert.equal(concurrent.filter(Boolean).length, 1);
  assert.deepEqual(reopened.list().map(r => r.phase), ["ready"]);
  assert.equal(publishes, 0);
});

// Use a fresh module so the blocked read happens inside the real startup scan.
async function recoveringStore(t: TestContext, f: Awaited<ReturnType<typeof spare>>, read: (path: unknown) => Promise<void>) {
  t.mock.module("node:fs/promises", { namedExports: {
    ...fs,
    readFile: async (...args: Parameters<typeof fs.readFile>) => { await read(args[0]); return fs.readFile(...args); },
    readdir: async (...args: Parameters<typeof fs.readdir>) => { await read(args[0]); return fs.readdir(...args); },
  } });
  const url = new URL("./prepared-worktree.ts", import.meta.url);
  url.searchParams.set("case", t.name);
  const fresh: typeof import("./prepared-worktree.js") = await import(url.href);
  const store = fresh.createReservationStore(join(f.stateDirectory, ".."), { warmSetup: f.targets.policy, verifyOrigin: async () => "main" });
  const planner = createWarmPlanner({ store, configuration: async () => f.config, stateDirectory: f.stateDirectory,
    files: f.targets.resolve, discover: f.discover, fetcher: false, syncCredentials: async () => {},
    publish: async () => { f.calls.publish++; throw new Error("unexpected publication"); } });
  t.after(() => planner.stop());
  return { store, planner };
}

for (const fault of ["directory", "ready", "retained"]) {
  test("incomplete " + fault + " read blocks refill until a complete scan", async t => {
    const f = await spare(t);
    const file = join(f.r.path, "README");
    if (fault === "retained") {
      await writeFile(file, "keep my edits");
      await f.store.retire(f.r.id);
    }
    const before = await readFile(f.record, "utf8");
    const inode = (await stat(f.r.path)).ino;
    const records = async () => (await fs.readdir(f.stateDirectory)).filter(n => n.startsWith("files-") && n.endsWith(".json"));
    let unavailable = true;
    const { planner, store } = await recoveringStore(t, f, async path => {
      if (unavailable && path === (fault === "directory" ? f.stateDirectory : f.record)) {
        throw Object.assign(new Error("unavailable"), { code: "EIO" });
      }
    });
    await planner.start();
    await planner.reconcileNow();
    assert.equal(store.needsRecovery(), fault === "directory" ? "all" : "files");
    assert.deepEqual(store.list(), []);
    assert.deepEqual(await records(), [f.r.id + ".json"]);
    assert.equal(await readFile(f.record, "utf8"), before);
    unavailable = false;
    await planner.reconcileNow();
    await planner.stop();
    assert.equal(store.needsRecovery(), undefined);
    assert.deepEqual(store.list().map(r => r.id), [f.r.id]);
    assert.deepEqual(await records(), [f.r.id + ".json"]);
    assert.equal((await stat(f.r.path)).ino, inode);
    assert.equal(await readFile(file, "utf8"), fault === "retained" ? "keep my edits" : "first");
    assert.equal(f.calls.publish, 0);
  });
}

for (const edited of [false, true]) {
  test("shutdown drains startup before a detached " + (edited ? "edited" : "clean") + " spare can change", async t => {
    const f = await spare(t);
    const receipt = JSON.stringify({ ...f.r, phase: "claiming" });
    await writeFile(f.record, receipt);
    await rename(f.parked, f.admin);
    const file = join(f.r.path, "README");
    if (edited) await writeFile(file, "keep");
    const inode = (await stat(f.r.path)).ino;
    let entered!: () => void, release!: () => void;
    const blocked = new Promise<void>(resolve => { entered = resolve; });
    const resume = new Promise<void>(resolve => { release = resolve; });
    const { planner, store } = await recoveringStore(t, f, async path => {
      if (path === f.record) { entered(); await resume; }
    });
    const start = planner.start();
    await blocked;
    let stopped = false;
    const stop = planner.stop().then(() => { stopped = true; });
    await new Promise(resolve => setImmediate(resolve));
    const early = stopped;
    release();
    await Promise.all([start, stop]);
    assert.equal(early, false);
    planner.replenish();
    await planner.reconcileNow();
    assert.deepEqual(store.list(), []);
    assert.equal(await readFile(f.record, "utf8"), receipt);
    assert.equal((await stat(f.r.path)).ino, inode);
    assert.equal(await readFile(file, "utf8"), edited ? "keep" : "first");
    const next = await f.make();
    await next.planner.reconcileNow();
    await next.planner.stop();
    assert.deepEqual(next.store.list().map(r => r.phase), [edited ? "retained" : "ready"]);
    if (edited) assert.equal(await readFile(file, "utf8"), "keep");
    assert.equal(f.calls.publish, 0);
  });
}

test("only the exact live branch and slug handoff can use a spare", async t => {
  const { config, repo, request, slots: [slot] } = await fixture(t);
  const claims = createFileClaims();
  const named = (branchName: string) => ({
    source: { kind: "worktree" as const, action: "branch-off" as const, projectId, branchName, worktreeSlug: "requested" },
    metadata: { [executionKey]: { connectionId, pool: slot.pool.profile, privileged: false } },
  });
  claims.remember(config, named("wrong-slug"), repo);
  assert.equal(claims.take({ ...request("wrong-slug"), slug: "different" }), undefined);
  const cancel = new AbortController();
  const intent = claims.begin(named("canceled"), cancel.signal);
  claims.remember(config, named("canceled"), repo, projectId, intent);
  cancel.abort();
  assert.equal(claims.take({ ...request("canceled"), slug: "requested" }), undefined);
  const original = named("race");
  const inFlight = claims.begin(original);
  claims.begin({ ...original, metadata: { [executionKey]: "local" } });
  claims.remember(config, original, repo, projectId, inFlight);
  assert.equal(claims.take({ ...request("race"), slug: "requested" }), undefined);
  claims.remember(config, named("exact"), repo);
  assert.equal(claims.take({ ...request("exact"), slug: "requested" })?.files, slot.files);
});

test("project callbacks wake the planner, replace stale APIs and fence Local through a failed lookup", async t => {
  const f = await fixture(t);
  const old = process.env.PASEO_HOME;
  process.env.PASEO_HOME = join(f.repo, "..");
  t.after(() => {
    if (old === undefined) delete process.env.PASEO_HOME;
    else process.env.PASEO_HOME = old;
  });
  const mock = async (name: string, replacements: Record<string, unknown>) => {
    const url = new URL("./" + name + ".ts", import.meta.url).href;
    t.mock.module(url, { namedExports: { ...await import(url), ...replacements } });
  };
  let publications = 0;
  let planner!: ReturnType<typeof createWarmPlanner>;
  let store!: ReturnType<typeof createReservationStore>;
  await mock("controller", { pools: f.discover, call: async () => { throw new Error("unexpected controller call"); } });
  await mock("ensure-socket", { serveEnsureSocket: async () => undefined });
  await mock("prepared-worktree", {
    createReservationStore: (root: string, options: Parameters<typeof createReservationStore>[1]) =>
      store = createReservationStore(root, { ...options, verifyOrigin: async () => "main" }),
  });
  await mock("warm-pool", {
    createWarmPlanner: (options: Parameters<typeof createWarmPlanner>[0]) => planner = createWarmPlanner({
      ...options, backgroundPreparation: false, discover: f.discover, fetcher: false,
      syncCredentials: async () => {}, publish: async () => { publications++; },
    }),
  });
  const { default: contribute } = await import("../index.server.js");
  type Callback = (input: unknown, context: unknown) => Promise<unknown>;
  const callbacks = new Map<string, Callback>();
  let create!: Callback;
  let delay: Promise<void> | undefined;
  const stop = contribute({
    registerSettings: () => ({ read: async () => {
      const current = delay;
      delay = undefined;
      await current;
      return { status: "ready", revision: "fixture", values: f.config };
    } }),
    handle(contract: { name: string }, callback: Callback) { callbacks.set(contract.name, callback); },
    addHook(name: string, callback: Callback) { callbacks.set(name, callback); return () => {}; },
    registerWorktreeManager(manager: { create: Callback }) { create = manager.create; return () => {}; },
  } as unknown as Parameters<typeof contribute>[0]);
  let available = true;
  const listings = [0, 0];
  const context = (index: number) => ({
    signal: new AbortController().signal,
    paseo: {
      projects: { list: async () => {
        listings[index]++;
        if (!available) throw new Error("directory offline");
        return { projects: f.projects };
      } },
      workspaces: { list: async () => ({ entries: [] }) },
    },
  });
  try {
    await planner.reconcileNow();
    assert.equal(store.list().length, 0);
    await callbacks.get("workspaces.list")!({}, context(0));
    await planner.reconcileNow();
    assert.ok(listings[0] > 0);
    const before = callbacks.get("workspace.create.before")!;
    let release!: () => void;
    delay = new Promise<void>(resolve => { release = resolve; });
    const earlier = before({ request: {
      source: { kind: "worktree", projectId, action: "branch-off", branchName: "local", baseBranch: ref },
      metadata: { [executionKey]: "local" },
    } }, context(0));
    const ctx = context(1);
    await callbacks.get("agent.turn.before")!({ agent: { id: "test" } }, ctx);
    await planner.reconcileNow();
    assert.ok(listings[1] > 0);
    assert.deepEqual(store.list().map(r => r.phase), ["ready", "ready"]);
    release();
    await earlier;
    const last = listings[1];
    await planner.reconcileNow();
    assert.ok(listings[1] > last, "late completion restored the old project API");
    const original = {
      source: { kind: "worktree", projectId, action: "branch-off", branchName: "named", worktreeSlug: "same", baseBranch: ref },
      metadata: { [executionKey]: { connectionId, pool: "first", privileged: false } },
    };
    await before({ request: original }, ctx);
    available = false;
    await before({ request: { ...original, metadata: { [executionKey]: "local" } } }, ctx);
    available = true;
    assert.equal(await create({ ...f.request("named"), slug: "same" }, ctx), undefined);
    assert.deepEqual(store.list().map(r => r.phase), ["ready", "ready"]);
    assert.equal(git(f.repo, "branch", "--list", "named"), "");
    assert.equal(publications, 0);
  } finally {
    await stop();
  }
});
