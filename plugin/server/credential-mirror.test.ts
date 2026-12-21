import assert from "node:assert/strict";
import { mkdir, mkdtemp, readdir, readFile, realpath, rm, stat, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { mirrorContent, mirrorRoot, redactions, syncCredentialMirror } from "./credential-mirror.js";

async function home(t: { after(fn: () => unknown): void }) {
  const root = await realpath(await mkdtemp(join(tmpdir(), "credential-mirror-")));
  t.after(() => rm(root, { recursive: true, force: true }));
  await mkdir(join(root, ".claude"));
  await mkdir(join(root, ".codex"));
  return root;
}
const claude = (access: string) => JSON.stringify({ claudeAiOauth: {
  accessToken: access, refreshToken: "sk-ant-ort01-SECRET", expiresAt: 1, refreshTokenExpiresAt: 2,
  scopes: ["user:inference"], subscriptionType: "max" } });
const codex = JSON.stringify({ OPENAI_API_KEY: null, tokens: { id_token: "x.y.z", access_token: "at", refresh_token: "rt-SECRET", account_id: "a" } });

test("the mirror holds every provider file, with no refresh token, and updates in place", async (t) => {
  const root = await home(t);
  await writeFile(join(root, ".claude/.credentials.json"), claude("first"), { mode: 0o600 });
  await writeFile(join(root, ".claude/settings.json"), "{\"theme\":\"dark\"}");
  await writeFile(join(root, ".codex/auth.json"), codex, { mode: 0o600 });
  const logs: string[] = [];
  const results = await syncCredentialMirror(root, (message) => logs.push(message));
  assert.deepEqual(results.map(({ file, state }) => [file, state]), [
    [".claude/.credentials.json", "written"], [".claude/settings.json", "written"],
    [".codex/auth.json", "written"], [".codex/config.toml", "absent"], [".codex/.credentials.json", "written"],
  ]);
  const mirror = (file: string) => join(root, mirrorRoot, file);
  const claudeMirror = JSON.parse(await readFile(mirror(".claude/.credentials.json"), "utf8"));
  assert.deepEqual(claudeMirror.claudeAiOauth, { accessToken: "first", expiresAt: 1, scopes: ["user:inference"], subscriptionType: "max" });
  assert.equal(JSON.parse(await readFile(mirror(".codex/auth.json"), "utf8")).tokens.refresh_token, "");
  assert.equal(await readFile(mirror(".claude/settings.json"), "utf8"), "{\"theme\":\"dark\"}");
  for (const file of [".claude/.credentials.json", ".codex/auth.json"]) {
    assert.doesNotMatch(await readFile(mirror(file), "utf8"), /SECRET/);
    assert.equal((await stat(mirror(file))).mode & 0o777, 0o600);
  }
  assert.equal(logs.length, 0);

  // A daemon refresh is written into the same inode that running workspaces have mounted.
  const inode = (await stat(mirror(".claude/.credentials.json"))).ino;
  await writeFile(join(root, ".claude/.credentials.json"), claude("second"));
  const again = await syncCredentialMirror(root, (message) => logs.push(message));
  assert.equal(again.find(({ file }) => file === ".claude/.credentials.json")?.state, "written");
  assert.equal(again.find(({ file }) => file === ".claude/settings.json")?.state, "unchanged");
  assert.equal((await stat(mirror(".claude/.credentials.json"))).ino, inode);
  assert.equal(JSON.parse(await readFile(mirror(".claude/.credentials.json"), "utf8")).claudeAiOauth.accessToken, "second");
});

test("a mapped file that can't be parsed is never copied, and the mirror never follows links", async (t) => {
  const root = await home(t);
  await writeFile(join(root, ".claude/.credentials.json"), "{\"claudeAiOauth\":{\"refreshToken\":\"SECRET\"");
  await writeFile(join(root, ".codex/auth.json"), codex);
  await mkdir(join(root, mirrorRoot, ".codex"), { recursive: true });
  const elsewhere = join(root, "elsewhere");
  await writeFile(elsewhere, "untouched");
  await symlink(elsewhere, join(root, mirrorRoot, ".codex/auth.json"));
  // kubelet leaves an empty directory for a subPath that didn't exist yet.
  await mkdir(join(root, mirrorRoot, ".claude/settings.json"), { recursive: true });
  await writeFile(join(root, ".claude/settings.json"), "{}");
  const logs: string[] = [];
  const results = await syncCredentialMirror(root, (message) => logs.push(message));
  assert.deepEqual(results.map(({ file, state }) => [file, state]), [
    [".claude/.credentials.json", "refused"], [".claude/settings.json", "written"],
    [".codex/auth.json", "refused"], [".codex/config.toml", "absent"], [".codex/.credentials.json", "written"],
  ]);
  await assert.rejects(stat(join(root, mirrorRoot, ".claude/.credentials.json")));
  assert.equal(await readFile(elsewhere, "utf8"), "untouched");
  assert.equal(await readFile(join(root, mirrorRoot, ".claude/settings.json"), "utf8"), "{}");
  assert.match(logs.join("\n"), /not valid JSON.*never copied with its refresh token/);
  assert.match(logs.join("\n"), /is a symlink/);
});

test("every redaction keeps the file loadable and removes or empties the refresh token", () => {
  const log = () => {};
  assert.deepEqual(Object.keys(redactions).sort(), [".claude/.credentials.json", ".codex/auth.json"]);
  const claudeOut = JSON.parse(mirrorContent(".claude/.credentials.json", Buffer.from(claude("a")), log)!.toString());
  assert.equal("refreshToken" in claudeOut.claudeAiOauth, false);
  assert.equal("refreshTokenExpiresAt" in claudeOut.claudeAiOauth, false);
  const codexOut = JSON.parse(mirrorContent(".codex/auth.json", Buffer.from(codex), log)!.toString());
  assert.equal(codexOut.tokens.refresh_token, "");
  assert.equal(codexOut.tokens.access_token, "at");
  assert.equal(mirrorContent(".codex/auth.json", Buffer.from("[]"), log), undefined);
  assert.equal(mirrorContent(".codex/config.toml", Buffer.from("model = 'x'"), log)?.toString(), "model = 'x'");
});

test("refresh tokens are removed at every depth, including Claude's MCP server logins", () => {
  const log = () => {};
  const source = { claudeAiOauth: { accessToken: "a", refreshToken: "r1" },
    mcpOAuth: { "server|1": { accessToken: "m", refreshToken: "r2", clientId: "c" } }, other: [{ refresh_token: "r3" }] };
  const out = JSON.parse(mirrorContent(".claude/.credentials.json", Buffer.from(JSON.stringify(source)), log)!.toString());
  assert.deepEqual(out, { claudeAiOauth: { accessToken: "a" }, mcpOAuth: { "server|1": { accessToken: "m", clientId: "c" } }, other: [{}] });
  const codexOut = JSON.parse(mirrorContent(".codex/auth.json",
    Buffer.from(JSON.stringify({ tokens: { refresh_token: "r", access_token: "a" }, last_refresh: "t" })), log)!.toString());
  assert.deepEqual(codexOut, { tokens: { refresh_token: "", access_token: "a" }, last_refresh: "t" });
});

test("the mirror refuses a symlinked directory, follows a symlinked source and logs out a removed one", async (t) => {
  const root = await home(t);
  // A dotfile manager's symlink is followed to the daemon's real file.
  await writeFile(join(root, "real-credentials.json"), claude("linked"));
  await symlink(join(root, "real-credentials.json"), join(root, ".claude/.credentials.json"));
  await writeFile(join(root, ".codex/auth.json"), codex);
  // A symlinked mirror directory would redirect the write elsewhere.
  const outside = join(root, "outside");
  await mkdir(outside);
  await mkdir(join(root, mirrorRoot), { recursive: true });
  await symlink(outside, join(root, mirrorRoot, ".codex"));
  const logs: string[] = [];
  const results = await syncCredentialMirror(root, (message) => logs.push(message));
  assert.deepEqual(results.map(({ file, state }) => [file, state]), [
    [".claude/.credentials.json", "written"], [".claude/settings.json", "absent"],
    [".codex/auth.json", "refused"], [".codex/config.toml", "absent"], [".codex/.credentials.json", "refused"],
  ]);
  assert.equal(JSON.parse(await readFile(join(root, mirrorRoot, ".claude/.credentials.json"), "utf8")).claudeAiOauth.accessToken, "linked");
  assert.deepEqual(await readdir(outside), []);
  assert.match(logs.join("\n"), /must be a directory owned by the daemon user/);
  // The daemon logged out: workspaces see a logged-out file, not the last access token.
  await rm(join(root, ".claude/.credentials.json"));
  await syncCredentialMirror(root, (message) => logs.push(message));
  assert.equal(await readFile(join(root, mirrorRoot, ".claude/.credentials.json"), "utf8"), "{}");
});

test("a transient error on the daemon's file leaves the mirror unchanged", async (t) => {
  const root = await home(t);
  await writeFile(join(root, ".claude/.credentials.json"), claude("kept"));
  await syncCredentialMirror(root, () => {});
  // A loop makes stat fail with ELOOP, which is not a missing file.
  await rm(join(root, ".claude/.credentials.json"));
  await symlink(join(root, ".claude/.credentials.json"), join(root, ".claude/.credentials.json"));
  const logs: string[] = [];
  const results = await syncCredentialMirror(root, (message) => logs.push(message));
  assert.equal(results[0]?.state, "refused");
  assert.equal(JSON.parse(await readFile(join(root, mirrorRoot, ".claude/.credentials.json"), "utf8")).claudeAiOauth.accessToken, "kept");
});

test("the Codex MCP OAuth mirror preserves the daemon store and clears it on logout", async (t) => {
  const root = await home(t);
  const relative = ".codex/.credentials.json";
  const source = join(root, relative);
  const mirror = join(root, mirrorRoot, relative);
  await syncCredentialMirror(root);
  assert.equal(await readFile(mirror, "utf8"), "{}");
  const inode = (await stat(mirror)).ino;
  const credentials = JSON.stringify({ linear: { access_token: "fixture-access", refresh_token: "fixture-refresh" } });
  await writeFile(source, credentials);
  await syncCredentialMirror(root);
  assert.equal(await readFile(mirror, "utf8"), credentials);
  assert.equal((await stat(mirror)).mode & 0o777, 0o600);
  await rm(source);
  await syncCredentialMirror(root);
  assert.equal(await readFile(mirror, "utf8"), "{}");
  assert.equal((await stat(mirror)).ino, inode);
});
