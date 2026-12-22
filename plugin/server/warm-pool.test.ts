import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdir, mkdtemp, readFile, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import type { Configuration } from "../shared/settings.js";
import type { PoolKey, Reservation, ReservationStore } from "./prepared-worktree.js";
import { createWarmPlanner } from "./warm-pool.js";
import { createReservationStore } from "./prepared-worktree.js";
import { resolveRepo } from "./repo.js";
import { createSetupGate } from "./worktree-setup.js";
import { warmSubmodulePolicy } from "./warm-checkout.js";

function fakeStore() {
  const reservations = new Map<string, Reservation>();
  let next = 0;
  const store = {
    list: () => [...reservations.values()].map((r) => ({ ...r })),
    async load() {},
    async prepare(projectId: string, repo: string, ref: string, pool: PoolKey | null) {
      const id = String(++next).padStart(32, "0");
      const r: Reservation = {
        id, projectId, repo, ref: ref.startsWith("refs/") ? ref : `refs/heads/${ref}`, commit: "c", pool,
        commonDir: repo + "/.git", path: `/wt/hash/${id}`, phase: "ready", created: Date.now(),
      };
      reservations.set(id, r);
      return { ...r };
    },
    async claim() { return undefined; },
    async retire(id: string) { reservations.delete(id); },
    async refresh() {},
    async sweepLegacy() { return { removed: [], kept: [] }; },
  };
  return { store: store as unknown as ReservationStore, reservations };
}

test("publication keeps an acknowledged claim even when it starts during reconciliation", async (t) => {
  const { store, reservations } = fakeStore();
  const pool = { connectionId: "demo", profile: "standard" };
  // A claim can unpark the admin directory after the planner snapshots a Ready reservation.
  const root = await mkdtemp(join(await realpath(tmpdir()), "claim-publication-"));
  const repo = join(root, "repo");
  execFileSync("git", ["init", "-qb", "main", repo]);
  execFileSync("git", ["-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.test",
    "commit", "-qm", "base", "--allow-empty"]);
  const entry = (await store.prepare("project", repo, "main", pool))!;
  const reservation = reservations.get(entry.id)!;
  let now = Date.now();
  t.mock.method(Date, "now", () => now);
  let onProtection = () => {};
  const publications: { id: string; claimed: boolean }[][] = [];
  const planner = createWarmPlanner({
    store, fetcher: false, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
    configuration: async () => ({
      connections: [{ id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: "/token", gateway: true }],
    }) as Configuration,
    discover: async () => [{ id: "standard", label: "Standard", privileged: false, warmPoolCount: 1 }],
    protectGit: async () => { onProtection(); }, syncCredentials: async () => {},
    credentialRevision: async () => "0".repeat(64),
    publish: async (_connection, body) => {
      const { reservations } = body as { reservations: (typeof publications)[number] };
      publications.push(reservations.map(({ id, claimed }) => ({ id, claimed })));
      return { reservations: reservations.map(({ id }) => ({ id, state: "ready" })) };
    },
  });
  try {
    await planner.draft("project", repo, "main", { connectionId: pool.connectionId, pool: pool.profile });
    await planner.reconcileNow();
    assert.ok(publications.at(-1)?.some(({ id, claimed }) => id === entry.id && !claimed));
    onProtection = () => {
      reservation.phase = "claiming";
      reservation.claimHoldUntil = now + 1000;
      onProtection = () => {};
      throw new Error("The claim already unparked this checkout.");
    };
    await planner.reconcileNow();
    assert.ok(publications.at(-1)?.some(({ id, claimed }) => id === entry.id && claimed));
    await planner.reconcileNow();
    assert.ok(publications.at(-1)?.some(({ id, claimed }) => id === entry.id && claimed));
    now += 1000;
    await planner.reconcileNow();
    assert.ok(!publications.at(-1)?.some(({ id }) => id === entry.id), "an abandoned claim cannot keep its standby");
  } finally {
    await planner.stop();
    await rm(root, { force: true, recursive: true });
  }
});

test("each controller pool keeps warmPoolCount checkouts for its most recent targets and publishes them", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-"));
  // Track no real provider files from the developer's home.
  const home = process.env.HOME;
  process.env.HOME = root;
  try {
    const repos: Record<string, string> = {};
    for (const name of ["one", "two"]) {
      const repo = join(root, name);
      await mkdir(repo);
      execFileSync("git", ["-C", repo, "init", "-q", "-b", "main"]);
      await writeFile(join(repo, "f"), name);
      execFileSync("git", ["-C", repo, "add", "f"]);
      execFileSync("git", ["-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "i"]);
      repos[name] = repo;
    }
    const { store, reservations } = fakeStore();
    const connection = { id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: "/token", gateway: true };
    const published: { profile: string; reservations: { id: string; root: string; gitDir: string; claimed: boolean }[] }[] = [];
    let counts: Record<string, number> = { docker: 2 };
    const assigned = new Set<string>();
    const planner = createWarmPlanner({
      fetcher: false,
      syncCredentials: async () => {},
      protectGit: async () => {},
      credentialRevision: async () => "0".repeat(64),
      configuration: async () => ({ connections: [connection] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
      discover: async () => Object.entries(counts).map(([id, warmPoolCount]) =>
        ({ id, label: id, privileged: id === "docker", warmPoolCount })),
      publish: async (_connection, body) => {
        const request = body as (typeof published)[number];
        published.push(request);
        return { reservations: request.reservations.map(({ id }) => ({ id, state: assigned.has(id) ? "assigned" : "ready" })) };
      },
    });
    await planner.start();
    const docker = { connectionId: "demo", profile: "docker" };
    // Nothing is prepared until New workspace names a target; the empty list retires old standbys.
    await planner.reconcileNow();
    assert.equal(published.at(-1)?.profile, "docker");
    assert.deepEqual(published.at(-1)?.reservations, []);

    await planner.draft("p1", repos.one!, "main", { connectionId: docker.connectionId, pool: docker.profile });
    assert.deepEqual(planner.preference(repos.one!, "refs/heads/main"), docker);
    for (let i = 0; i < 4; i++) await planner.reconcileNow();
    assert.deepEqual(store.list().map((r) => [r.repo, r.ref, r.pool?.profile]),
      [[repos.one, "refs/heads/main", "docker"], [repos.one, "refs/heads/main", "docker"]]);
    const last = published.at(-1)!;
    assert.deepEqual(last.reservations.map(({ root, gitDir, claimed }) => [root.startsWith("/wt/hash/"), gitDir, claimed]),
      [[true, repos.one + "/.git", false], [true, repos.one + "/.git", false]]);

    // A second target shares the slots round-robin.
    await planner.created("p2", repos.two!, "main", { connectionId: docker.connectionId, pool: docker.profile });
    for (let i = 0; i < 4; i++) await planner.reconcileNow();
    assert.deepEqual(store.list().map((r) => r.repo).sort(), [repos.one, repos.two].sort());

    // A claimed checkout is published as claimed until the controller reports it assigned.
    const [claimed] = store.list();
    reservations.get(claimed!.id)!.phase = "claimed";
    reservations.get(claimed!.id)!.claimedAt = Date.now();
    await planner.reconcileNow();
    assert.ok(published.at(-1)!.reservations.some(({ id, claimed: c }) => id === claimed!.id && c));
    assigned.add(claimed!.id);
    await planner.reconcileNow();
    assert.ok(!store.list().some((r) => r.id === claimed!.id));
    for (let i = 0; i < 3; i++) await planner.reconcileNow();
    assert.equal(store.list().filter((r) => r.phase === "ready").length, 2);

    planner.stop();

    // Disabling the pool retires its unclaimed checkouts.
    counts = {};
    const restarted = createWarmPlanner({
      fetcher: false,
      syncCredentials: async () => {},
      protectGit: async () => {},
      credentialRevision: async () => "0".repeat(64),
      configuration: async () => ({ connections: [connection] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
      discover: async () => [], publish: async () => ({ reservations: [] }),
    });
    await restarted.start();
    await restarted.reconcileNow();
    restarted.stop();
    assert.deepEqual(store.list().filter((r) => r.phase === "ready"), []);
  } finally {
    process.env.HOME = home;
    await rm(root, { recursive: true, force: true });
  }
});

test("a Local draft prepares one unbound checkout and is preferred for claims", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-"));
  try {
    const repo = join(root, "repo");
    await mkdir(repo);
    execFileSync("git", ["-C", repo, "init", "-q", "-b", "main"]);
    await writeFile(join(repo, "f"), "x");
    execFileSync("git", ["-C", repo, "add", "f"]);
    execFileSync("git", ["-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "i"]);
    const { store } = fakeStore();
    const planner = createWarmPlanner({
      fetcher: false,
      syncCredentials: async () => {},
      protectGit: async () => {},
      credentialRevision: async () => "0".repeat(64),
      configuration: async () => ({ connections: [] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
    });
    await planner.start();
    await planner.draft("p", repo, "main", "local");
    await planner.reconcileNow();
    await planner.reconcileNow();
    assert.deepEqual(store.list().map((r) => [r.repo, r.pool]), [[repo, null]]);
    assert.equal(planner.preference(repo, "refs/heads/main"), null);
    assert.equal(planner.preference(repo, "refs/heads/other"), undefined);
    // The created workspace's actual Execution overrides the draft.
    await planner.created("p", repo, "main", { connectionId: "demo", pool: "docker" });
    assert.deepEqual(planner.preference(repo, "refs/heads/main"), { connectionId: "demo", profile: "docker" });
    await planner.stop();
    const saved = await readFile(join(root, "state", "targets.json"));
    await planner.draft("p", repo, "main", "local");
    await planner.created("p", repo, "main", "local");
    assert.deepEqual(planner.preference(repo, "refs/heads/main"), { connectionId: "demo", profile: "docker" });
    assert.deepEqual(await readFile(join(root, "state", "targets.json")), saved);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("the planner keeps the credential mirror current even without warm pools", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-sync-"));
  let syncs = 0;
  const planner = createWarmPlanner({
      fetcher: false,
    syncCredentials: async () => { syncs++; },
    credentialRevision: async () => "0".repeat(64),
    configuration: async () => ({ connections: [] }) as unknown as Configuration,
    store: fakeStore().store, stateDirectory: join(root, "state"), intervalMs: 3_600_000, credentialIntervalMs: 10,
  });
  try {
    await planner.start();
    await new Promise((resolve) => setTimeout(resolve, 60));
    assert.ok(syncs >= 3, `synced ${syncs} times`);
  } finally {
    planner.stop();
    await rm(root, { recursive: true, force: true });
  }
});

test("a moving base never changes the published reservation, so its Ready warm pod is kept and claimed", async () => {
  const { createReservationStore } = await import("./prepared-worktree.js");
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-base-"));
  try {
    const repo = join(root, "repo");
    await mkdir(repo);
    const git = (...args: string[]) => execFileSync("git", ["-C", repo, ...args], { stdio: "pipe" }).toString().trim();
    git("init", "-q", "-b", "main");
    const commit = async (content: string) => {
      await writeFile(join(repo, "f"), content);
      git("add", "f");
      git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", content);
    };
    await commit("one");
    const store = createReservationStore(join(root, "worktrees"));
    const connection = { id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: "/token", gateway: true };
    const published: string[][] = [];
    const planner = createWarmPlanner({
      fetcher: false,
      syncCredentials: async () => {},
      protectGit: async () => {},
      credentialRevision: async () => "0".repeat(64),
      credentialIntervalMs: 3_600_000,
      configuration: async () => ({ connections: [connection] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
      discover: async () => [{ id: "docker", label: "Docker", privileged: true, warmPoolCount: 1 }],
      publish: async (_connection, body) => {
        const { reservations } = body as { reservations: { id: string; claimed: boolean }[] };
        published.push(reservations.map(({ id, claimed }) => `${id}:${claimed}`));
        return { reservations: reservations.map(({ id }) => ({ id, state: "ready" })) };
      },
    });
    await planner.start();
    const docker = { connectionId: "demo", profile: "docker" };
    await planner.draft("p", repo, "main", { connectionId: docker.connectionId, pool: docker.profile });
    for (let i = 0; i < 3; i++) await planner.reconcileNow();
    const [reserved] = store.list();
    assert.ok(reserved);
    // The base moves twice while the workspace is being drafted; each pass refreshes in place.
    for (const content of ["two", "three"]) {
      await commit(content);
      await planner.reconcileNow();
      assert.deepEqual(store.list().map((r) => [r.id, r.commit]), [[reserved.id, git("rev-parse", "main")]]);
    }
    // It moves once more right before creation; the claim still adopts the same reservation.
    await commit("four");
    const claimed = await store.claim({
      kind: "branch-off", repoRoot: repo, sourceCheckout: repo, untrusted: false,
      slug: "w", branch: "w", path: join(root, "native"), baseRef: "refs/heads/main",
    }, docker);
    assert.equal(claimed?.path, reserved.path);
    await planner.reconcileNow();
    planner.stop();
    // Every publish carried the same reservation ID, so the controller never replaced its pod.
    const ids = new Set(published.flat().map((entry) => entry.split(":")[0]));
    assert.ok(ids.has(reserved.id));
    const first = published.findIndex((entries) => entries.some((entry) => entry.startsWith(reserved.id)));
    assert.ok(first >= 0);
    assert.ok(published.slice(first).every((entries) => entries.some((entry) => entry.startsWith(reserved.id))),
      "never dropped from a publish once prepared");
    assert.ok(published.at(-1)!.includes(`${reserved.id}:true`));
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("the planner hands ready remote-tracking bases to the background fetcher, once each", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-fetch-"));
  try {
    const { store, reservations } = fakeStore();
    const base = { projectId: "p", commonDir: "/r/.git", commit: "c", pool: null, created: Date.now() };
    for (const [id, ref, phase] of [["1", "refs/remotes/origin/main", "ready"], ["2", "refs/remotes/origin/main", "ready"],
      ["3", "refs/heads/main", "ready"], ["4", "refs/remotes/origin/dev", "claimed"]] as const) {
      reservations.set(id, { ...base, id, repo: "/r", ref, phase, path: `/wt/${id}` });
    }
    const ticks: unknown[] = [];
    const planner = createWarmPlanner({
      fetcher: { tick: async (targets) => { ticks.push(targets); }, status: () => ({}), stop() {} },
      syncCredentials: async () => {}, credentialRevision: async () => "0".repeat(64), credentialIntervalMs: 3_600_000,
      configuration: async () => ({ connections: [] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
    });
    await planner.reconcileNow();
    planner.stop();
    assert.deepEqual(ticks[0], [{ repo: "/r", ref: "refs/remotes/origin/main" }]);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("the daemon log says when the controller replaced a warm pod and when publishing fails or recovers", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-log-"));
  const home = process.env.HOME;
  process.env.HOME = root;
  try {
    const repo = join(root, "repo");
    await mkdir(repo);
    execFileSync("git", ["-C", repo, "init", "-q", "-b", "main"]);
    await writeFile(join(repo, "f"), "x");
    execFileSync("git", ["-C", repo, "add", "f"]);
    execFileSync("git", ["-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "i"]);
    const { store } = fakeStore();
    const connection = { id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: "/token", gateway: true };
    let answer: (ids: string[]) => unknown = (ids) => ({ reservations: ids.map((id) => ({ id, state: "ready" })) });
    const logs: string[] = [];
    const planner = createWarmPlanner({
      fetcher: false, syncCredentials: async () => {}, protectGit: async () => {},
      credentialRevision: async () => "0".repeat(64),
      configuration: async () => ({ connections: [connection] }) as unknown as Configuration,
      store, stateDirectory: join(root, "state"), intervalMs: 3_600_000, log: (message) => logs.push(message),
      discover: async () => [{ id: "standard", label: "Pod", privileged: false, warmPoolCount: 1 }],
      publish: async (_connection, body) => answer((body as { reservations: { id: string }[] }).reservations.map(({ id }) => id)),
    });
    await planner.start();
    await planner.draft("p1", repo, "main", { connectionId: "demo", pool: "standard" });
    for (let i = 0; i < 3; i++) await planner.reconcileNow();
    const [reserved] = store.list();
    const events = () => logs.map((line) => JSON.parse(line));
    assert.deepEqual(events().map(({ outcome }) => outcome), ["eligible", "ready"]);
    assert.ok(events().every(({ reservationId }) => reservationId === reserved!.id));

    answer = (ids) => ({ reservations: ids.map((id) => ({ id, state: "starting",
      replaced: { reason: "revision-mismatch", detail: "credentials/provider files changed" } })) });
    await planner.reconcileNow();
    await planner.reconcileNow();
    assert.deepEqual(events().slice(2).map(({ outcome }) => outcome), ["retry", "starting"]);
    assert.equal(events()[2].reason, "revision-mismatch");

    // A failure is logged when it starts or changes, not on every pass, and its recovery once.
    answer = () => { throw new Error("More unclaimed reservations than the profile's warmPoolCount."); };
    await planner.reconcileNow();
    await planner.reconcileNow();
    answer = (ids) => ({ reservations: ids.map((id) => ({ id, state: "ready" })) });
    await planner.reconcileNow();
    await planner.reconcileNow();
    assert.deepEqual(events().slice(4).map(({ outcome }) => outcome), ["failed", "ready", "ready"]);
    assert.doesNotMatch(logs.join("\n"), /credentials\/provider|warmPoolCount|https?:|\/token/);
    planner.stop();
  } finally {
    process.env.HOME = home;
    await rm(root, { recursive: true, force: true });
  }
});

test("a verified project publishes all 46 cached modules before claim", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "warm-modules-"));
  const repo = join(root, "repo");
  const moduleSource = join(root, "module");
  const git = (cwd: string, ...args: string[]) => execFileSync("git", ["-C", cwd, "-c", "user.name=Test",
    "-c", "user.email=test@example.test", ...args], { stdio: "pipe" }).toString().trim();
  const pool = { connectionId: "demo", profile: "docker" };
  const entry = { repository: repo, command: ["bash", join(repo, ".paseo", "setup-worktree.sh")], timeoutSeconds: 30 };
  const origin = "git@code.example.test:maps/pipeline.git";
  const setupLog = join(root, "setup.log");
  let verified = 0;
  let policy = entry;
  let podState = "starting";
  const publications: { id: string; submodules?: { module: string; admin: string }[] }[][] = [];
  const store = createReservationStore(join(root, "worktrees"), {
    async warmSetup(r) {
      return warmSubmodulePolicy(policy, r);
    },
    async verifyOrigin() { verified++; return "main"; },
  });
  const planner = createWarmPlanner({
    store, fetcher: false, stateDirectory: join(root, "planner"), intervalMs: 3_600_000,
    configuration: async () => ({
      connections: [{ id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: "/token", gateway: true }],
    }) as Configuration,
    discover: async () => [{ id: "docker", label: "Docker", privileged: true, warmPoolCount: 1 }],
    credentialRevision: async () => "0".repeat(64), syncCredentials: async () => {},
    publish: async (_connection, body) => {
      const { reservations } = body as { reservations: (typeof publications)[number] };
      publications.push(reservations);
      return { reservations: reservations.map(({ id }) => ({ id, state: podState })) };
    },
  });
  try {
    await mkdir(repo);
    await mkdir(moduleSource);
    git(repo, "init", "-qb", "main");
    git(repo, "remote", "add", "origin", origin);
    git(moduleSource, "init", "-qb", "main");
    git(moduleSource, "commit", "-qm", "module", "--allow-empty");
    const commit = git(moduleSource, "rev-parse", "HEAD");
    await mkdir(join(repo, ".git", "modules"));
    const names = Array.from({ length: 46 }, (_, i) => `m${String(i).padStart(2, "0")}`);
    for (const name of names) {
      git(root, "clone", "-q", "--bare", "--no-hardlinks", moduleSource, join(repo, ".git", "modules", name));
      git(join(repo, ".git", "modules", name), "remote", "set-url", "origin", `https://code.example.test/maps/${name}`);
      git(repo, "update-index", "--add", "--cacheinfo", `160000,${commit},${name}`);
    }
    await writeFile(join(repo, ".gitmodules"), names.map((name) =>
      `[submodule "${name}"]\n\tpath = ${name}\n\turl = https://code.example.test/maps/${name}\n`).join(""));
    await mkdir(join(repo, ".paseo"));
    const wrapperContents = `printf 'setup\\n' >> "${setupLog}"\n`;
    await writeFile(entry.command[1]!, wrapperContents);
    await writeFile(join(repo, "paseo.json"), '{"scripts":{"setup":"exit 90"}}');
    git(repo, "add", ".gitmodules", ".paseo", "paseo.json");
    git(repo, "commit", "-qm", "project");
    git(repo, "update-ref", "refs/remotes/origin/main", "HEAD");
    // A plain linked checkout gives the cold plan before the daemon initializes submodules.
    const empty = (await store.prepare("project", repo, "main", null))!;
    const request = { kind: "branch-off", repoRoot: repo, sourceCheckout: repo, baseRef: "refs/heads/main",
      branch: "feature", slug: "feature", path: join(root, "feature"), untrusted: false } as const;
    const cold = await store.claim({ ...request, branch: "cold" }, null);
    assert.ok(cold);
    assert.deepEqual((await resolveRepo(empty.path)).git, { layout: "linked", admin: empty.id });
    await planner.draft("project", repo, "main", { connectionId: pool.connectionId, pool: pool.profile });
    await planner.reconcileNow();
    const [staged] = publications.at(-1)!;
    assert.equal(verified, 1);
    assert.deepEqual(staged?.submodules?.map(({ module }) => module), names);
    assert.equal(await store.claim(request, pool), undefined);
    await assert.rejects(readFile(setupLog), { code: "ENOENT" });
    podState = "ready";
    await planner.reconcileNow();
    policy = { ...entry, timeoutSeconds: 31 };
    assert.equal(await store.claim(request, pool), undefined, "a changed setup policy invalidates readiness");
    policy = entry;
    await writeFile(entry.command[1]!, "# wrapper input changed\n");
    await writeFile(entry.command[1]!, wrapperContents);
    await planner.reconcileNow();
    const claimed = await store.claim(request, pool);
    assert.equal(claimed?.type, "created");
    if (claimed?.type !== "created") throw new Error("Missing claim.");
    const launch = await resolveRepo(claimed.path);
    assert.equal(launch.git.layout, "linked");
    if (launch.git.layout !== "linked") throw new Error("Missing linked Git layout.");
    assert.deepEqual(launch.git.submodules, staged?.submodules);
    const gate = createSetupGate({ home: root });
    const job = async () => ({ sourceCheckout: repo, worktree: claimed.path, entry });
    const setup = gate.schedule("workspace", job, async () => {});
    assert.equal(gate.schedule("workspace", job, async () => {}), setup);
    await setup;
    assert.equal(await readFile(setupLog, "utf8"), "setup\n");
  } finally {
    await planner.stop();
    await rm(root, { force: true, recursive: true });
  }
});

test("preparation rows follow active warm reservations and omit local and retired checkouts", async () => {
  const { store, reservations } = fakeStore();
  const pool = { connectionId: "demo", profile: "standard" };
  const planner = createWarmPlanner({
    store, fetcher: false, stateDirectory: "/unused",
    configuration: async () => ({ connections: [] }) as unknown as Configuration,
  });
  const pooled = await store.prepare("project", "/repo", "main", pool);
  const local = await store.prepare("project", "/repo", "main", null);
  const warm = reservations.get(pooled!.id)!;
  reservations.get(local!.id)!.phase = "preparing";
  warm.phase = "preparing";
  const expected = { reservationId: warm.id, connectionId: pool.connectionId, pool: pool.profile, startedAt: warm.created };
  assert.deepEqual(planner.preparations(), [{ ...expected, status: "checkout" }]);
  warm.submodules = [];
  assert.deepEqual(planner.preparations(), [{ ...expected, status: "submodules" }]);
  warm.checkpoint = true;
  assert.equal(planner.preparations()[0]?.startedAt, undefined);
  warm.phase = "retained";
  assert.deepEqual(planner.preparations(), []);
  warm.phase = "claimed";
  assert.deepEqual(planner.preparations(), []);
  await planner.stop();
});

test("autosized checkout surge retains a Ready fallback and honors a lower target during rotation", async (t) => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "planner-surge-"));
  t.mock.timers.enable({ apis: ["Date", "setTimeout"], now: Date.now() });
  const advance = (ms: number) => t.mock.timers.setTime(Date.now() + ms);
  const { store } = fakeStore();
  const connection = { id: "demo", name: "Demo", controllerUrl: "https://gateway.test", tokenFile: join(root, "token"), caFile: "", gateway: true };
  await writeFile(connection.tokenFile, "test token\n");
  const bounds = { min: 1, max: 4 };
  const execution = { connectionId: "demo", profile: "standard" };
  type Publish = { standbyTarget: number; reservations: { id: string; retireFor?: string }[] };
  const published: Publish[] = [];
  const ready = new Set<string>();
  const retired = new Set<string>();
  const planner = createWarmPlanner({
    fetcher: false, store, stateDirectory: join(root, "state"), intervalMs: 3_600_000,
    syncCredentials: async () => {},
    protectGit: async () => {},
    credentialRevision: async () => "0".repeat(64),
    configuration: async () => ({ connections: [connection] }) as unknown as Configuration,
    discover: async () => [{
      id: "standard", label: "Standard", privileged: false, warmPoolCount: 2,
      warmPoolSizing: bounds, warmPoolSurge: true,
    }],
    publish: async (_connection, body) => {
      const request = body as Publish;
      published.push(request);
      assert.ok(request.reservations.length <= request.standbyTarget * 2);
      return { reservations: request.reservations.map(({ id }) => ({
        id, state: retired.has(id) ? "retired" : ready.has(id) ? "ready" : "starting",
      })) };
    },
  });
  const run = async (count: number) => {
    for (let i = 0; i < count; i++) {
      advance(1000);
      await planner.reconcileNow();
    }
  };
  try {
    const repo = join(root, "repo");
    await mkdir(repo);
    execFileSync("git", ["-C", repo, "init", "-q", "-b", "main"]);
    execFileSync("git", ["-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--allow-empty", "-qm", "base"]);
    for (const branch of ["old-a", "old-b", "new-a", "new-b"]) execFileSync("git", ["-C", repo, "branch", branch]);

    await planner.created("project", repo, "old-a", { connectionId: execution.connectionId, pool: execution.profile });
    await run(2);
    const old = store.list().map(({ id }) => id);
    assert.equal(old.length, 2);
    const starting = await planner.observation(connection, "standard");
    assert.deepEqual(starting, { mode: "auto", ...bounds, target: 2, ready: 0, preparing: 2, demandPerMinute: undefined, p90LeadMs: undefined });
    old.forEach((id) => ready.add(id));
    await run(2);
    const settled = await planner.observation(connection, "standard");
    assert.equal(settled?.ready, 2);
    assert.equal(settled?.preparing, 0);
    assert.ok(settled?.p90LeadMs);
    assert.equal(await planner.observation(connection, "not-authorized"), undefined);

    await planner.created("project", repo, "new-a", { connectionId: execution.connectionId, pool: execution.profile });
    advance(1000);
    await planner.created("project", repo, "new-b", { connectionId: execution.connectionId, pool: execution.profile });
    await run(3);
    const rotating = published.at(-1)!;
    assert.equal(rotating.standbyTarget, 2);
    assert.equal(rotating.reservations.length, 4);
    assert.deepEqual(rotating.reservations.filter(({ retireFor }) => retireFor).map(({ id }) => id).sort(), old.sort());
    assert.equal(new Set(rotating.reservations.flatMap(({ retireFor }) => retireFor ?? [])).size, 2);

    // Low demand reduces the live target while both new Pods are starting.
    advance(125_000);
    await run(1);
    const downsized = published.at(-1)!;
    assert.equal(downsized.standbyTarget, 1);
    assert.equal(downsized.reservations.length, 2);
    const fallback = downsized.reservations.find(({ retireFor }) => retireFor)!;
    assert.ok(old.includes(fallback.id));
    assert.ok(store.list().some(({ id }) => id === fallback.id));
    assert.ok(!ready.has(fallback.retireFor!));

    ready.add(fallback.retireFor!);
    await run(1);
    assert.ok(store.list().some(({ id }) => id === fallback.id), "wait for retirement acknowledgment");
    retired.add(fallback.id);
    await run(2);
    assert.deepEqual(store.list().map(({ id }) => id), [fallback.retireFor]);
    assert.ok(await planner.observation(connection, "standard"));
    await writeFile(connection.tokenFile, "rotated token\n");
    assert.deepEqual(await planner.observation(connection, "standard"), { mode: "auto", ...bounds });
    await run(1);
    assert.equal((await planner.observation(connection, "standard"))?.p90LeadMs, undefined);
    advance(11_000);
    assert.deepEqual(await planner.observation(connection, "standard"), { mode: "auto", ...bounds });
  } finally {
    await planner.stop();
    await rm(root, { recursive: true, force: true });
  }
});
