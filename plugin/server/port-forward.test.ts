import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createSecureServer, type ServerHttp2Session } from "node:http2";
import { connect, createServer, type AddressInfo, type Socket } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { createPortForwards } from "./port-forward.js";

function open(hostPort: number) {
  return connect({ host: "127.0.0.1", port: hostPort });
}

async function exchange(hostPort: number) {
  const socket = open(hostPort);
  const chunks: Buffer[] = [];
  socket.on("data", (chunk: Buffer) => chunks.push(chunk));
  socket.end("request");
  await once(socket, "close");
  return Buffer.concat(chunks).toString();
}

test("workspace forwards isolate identical pod ports, survive replacement, and clean up", { timeout: 10_000 }, async () => {
  const dir = mkdtempSync(join(tmpdir(), "paseo-forward-"));
  const manager = createPortForwards();
  const sessions = new Set<ServerHttp2Session>();
  const sockets = new Set<Socket>();
  const pods = new Map([["team/first", "first-v1"], ["second", "second-v1"]]);
  const refused = new Set<string>();
  const openStreams = new Map<string, () => void>();
  const tokenFile = join(dir, "token");
  const caFile = join(dir, "cert.pem");
  writeFileSync(tokenFile, "test-token");
  execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
    "-keyout", "key.pem", "-out", "cert.pem", "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
  { cwd: dir, stdio: "ignore" });
  const gateway = createSecureServer({ key: readFileSync(join(dir, "key.pem")), cert: readFileSync(caFile) });
  gateway.on("session", (session) => {
    sessions.add(session);
    session.once("close", () => sessions.delete(session));
  });
  gateway.on("stream", (stream, headers) => {
    stream.on("error", () => {});
    assert.equal(headers.authorization, "Bearer test-token");
    assert.equal(headers["x-paseo-sandbox-profile"], "standard");
    const [, encoded, port] = /^\/v1\/gateway\/sandboxes\/([^/]+)\/port-forward\/(\d+)$/.exec(String(headers[":path"])) ?? [];
    const workspace = decodeURIComponent(encoded);
    const pod = pods.get(workspace);
    if (!pod) {
      refused.add(workspace);
      stream.respond({ ":status": 409 });
      stream.end();
      return;
    }
    stream.respond({ ":status": 200, "x-paseo-sandbox-api": "2" });
    stream.write(`${pod}/${port}:`);
    openStreams.set(workspace, () => stream.close());
    stream.on("data", (chunk: Buffer) => stream.write(chunk));
    stream.on("end", () => stream.end());
  });
  gateway.listen(0, "127.0.0.1");
  try {
    await once(gateway, "listening");
    const resolveRoute = async () => ({ controllerUrl: `https://127.0.0.1:${(gateway.address() as AddressInfo).port}`, tokenFile, caFile, pool: "standard" });
    const [[first, extra], [second]] = await Promise.all([
      manager.configure("team/first", [{ podPort: 3000 }, { podPort: 8080 }], resolveRoute),
      manager.configure("second", [{ podPort: 3000 }], resolveRoute),
    ]);
    assert.equal(first.host, "127.0.0.1");
    assert.notEqual(first.hostPort, second.hostPort);
    assert.deepEqual(await Promise.all([exchange(first.hostPort), exchange(second.hostPort), exchange(extra.hostPort)]),
      ["first-v1/3000:request", "second-v1/3000:request", "first-v1/8080:request"]);

    const old = open(first.hostPort);
    sockets.add(old);
    await once(old, "data");
    const oldClosed = once(old, "close");
    pods.delete("team/first");
    openStreams.get("team/first")?.();
    await oldClosed;
    const afterReplacement = exchange(first.hostPort);
    while (!refused.has("team/first")) await new Promise((resolve) => setTimeout(resolve, 10));
    pods.set("team/first", "first-v2");
    assert.equal(await afterReplacement, "first-v2/3000:request");
    assert.deepEqual(manager.list("team/first"), [first, extra]);

    const active = open(first.hostPort);
    sockets.add(active);
    await once(active, "data");
    const activeClosed = once(active, "close");
    await manager.stop("team/first");
    await activeClosed;
    assert.deepEqual(manager.list("team/first"), []);
    for (const { hostPort } of [first, extra]) {
      await assert.rejects(once(open(hostPort), "connect"), { code: "ECONNREFUSED" });
    }
    assert.equal(await exchange(second.hostPort), "second-v1/3000:request");

    const [explicit] = await manager.configure("team/first", [{ podPort: 3000, hostPort: first.hostPort }], resolveRoute);
    assert.deepEqual(explicit, first);
    const added = await manager.add("team/first", 8080, resolveRoute);
    assert.deepEqual(await manager.add("team/first", 8080, resolveRoute), added);
    assert.deepEqual(await manager.add("team/first", 3000, resolveRoute), explicit);
    assert.deepEqual(manager.list("team/first"), [explicit, added]);
    assert.equal(await exchange(added.hostPort), "first-v2/8080:request");
    assert.deepEqual(manager.list("second"), [second]);
    await assert.rejects(manager.configure("team/first", [
      { podPort: 5000 }, { podPort: 6000, hostPort: second.hostPort },
    ], resolveRoute), { code: "EADDRINUSE" });
    assert.deepEqual(manager.list("team/first"), [explicit, added]);
    const forwarded = open(explicit.hostPort);
    sockets.add(forwarded);
    await once(forwarded, "data");
    const forwardedClosed = once(forwarded, "close");
    assert.equal(await manager.remove("team/first", 3000, resolveRoute), true);
    await forwardedClosed;
    assert.equal(await manager.remove("team/first", 3000, resolveRoute), false);
    assert.deepEqual(manager.list("team/first"), [added]);
    assert.equal(await exchange(added.hostPort), "first-v2/8080:request");
    assert.equal(await exchange(second.hostPort), "second-v1/3000:request");
    assert.equal(await manager.remove("team/first", 8080, resolveRoute), true);
    assert.deepEqual(manager.list("team/first"), []);
    const listener = createServer().listen(first.hostPort, first.host);
    await once(listener, "listening");
    listener.close();
  } finally {
    for (const socket of sockets) socket.destroy();
    await manager.dispose();
    for (const session of sessions) session.destroy();
    await new Promise<void>((resolve) => gateway.close(() => resolve()));
    rmSync(dir, { recursive: true, force: true });
  }
});
