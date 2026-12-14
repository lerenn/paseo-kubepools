import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { connect } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

test("NFS aliases connect to a private tmpfs socket across reload", {
  skip: process.platform !== "linux",
}, async (t) => {
  const parent = await fs.mkdtemp(join(tmpdir(), "ensure-nfs-"));
  const directory = join(parent, "plugin");
  t.after(() => fs.rm(parent, { recursive: true, force: true }));
  t.mock.module("node:fs/promises", {
    namedExports: {
      ...fs,
      statfs: async (path: string) => path === directory
        ? { type: 0x6969 }
        : fs.statfs(path),
    },
  });
  const { serveEnsureSocket } = await import("./ensure-socket.js");
  const first = await serveEnsureSocket(directory, async () => {});
  assert.ok(first);
  t.after(first.close);
  const oldTarget = await fs.readlink(first.capacityPath);
  assert.match(oldTarget, /^\/dev\/shm\/paseo-ensure-/);
  assert.equal((await fs.stat(oldTarget)).mode & 0o777, 0o600);
  const second = await serveEnsureSocket(directory, async () => {});
  assert.ok(second);
  t.after(second.close);
  assert.equal(second.capacityPath, first.capacityPath);
  const newTarget = await fs.readlink(second.capacityPath);
  assert.notEqual(newTarget, oldTarget);
  await first.close();
  assert.equal(await fs.readlink(second.capacityPath), newTarget);
  const response = await new Promise<string>((resolve, reject) => {
    const client = connect(second.capacityPath);
    client.on("error", reject);
    client.setEncoding("utf8");
    let result = "";
    client.on("data", (chunk) => { result += chunk; });
    client.on("end", () => resolve(result));
    client.write(JSON.stringify({
      workspaceId: "workspace",
      cwd: "/tmp/worktree",
      expectedRoute: { connectionId: "anyshift", url: "https://gateway", profile: "anyshift-stack" },
    }) + "\n");
  });
  assert.deepEqual(JSON.parse(response), { capacityProtocol: 1, ok: true });
});
