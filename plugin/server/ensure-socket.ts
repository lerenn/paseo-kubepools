import { randomBytes } from "node:crypto";
import { chmod, mkdir, readdir, readlink, rename, rm, symlink } from "node:fs/promises";
import { createServer, type Server } from "node:net";
import { join } from "node:path";
import { z } from "zod";

const expectedRouteSchema = z.object({
  connectionId: z.string().min(1),
  url: z.string().url(),
  profile: z.string().min(1),
  privileged: z.boolean().optional(),
});
export type ExpectedRoute = z.infer<typeof expectedRouteSchema>;

export class EnsureRetry extends Error {}


// A launcher started by Paseo without the launch hook (a harness respawned with its saved wrap) finds
// no sandbox: it asks here, and the plugin runs the same launch as the hook, with all its checks.
// The socket lives in a directory only the daemon user can enter. One daemon per PASEO_HOME: a second
// daemon sharing it would remove the first one's socket.
//
// Wraps name the fixed path ensure.sock, a symlink to the current instance's own socket. A plugin
// reload points it at the new instance atomically; the old one removes only its own socket (Node
// unlinks a Unix socket's path when its server closes) and the link only while it still points there.
export async function serveEnsureSocket(
  directory: string,
  ensure: (request: { workspaceId: string; cwd: string; expectedRoute?: ExpectedRoute }, signal: AbortSignal) => Promise<void>,
  log: (message: string) => void = (message) => console.error(message),
): Promise<{ path: string; capacityPath: string; owner: string; close(): Promise<void> } | undefined> {
  const path = join(directory, "ensure.sock");
  const capacityPath = join(directory, "ensure-capacity.sock");
  const name = `ensure-${randomBytes(6).toString("hex")}.sock`;
  const own = join(directory, name);
  // Unix socket paths are limited to about 104 bytes.
  if (Buffer.byteLength(own) > 100) {
    log(`Kubernetes Sandbox: ${own} is too long for a socket; respawned agents won't restart a missing sandbox.`);
    return undefined;
  }
  await mkdir(directory, { recursive: true, mode: 0o700 });
  await chmod(directory, 0o700);
  const server: Server = createServer((socket) => {
    let input = "";
    const disconnect = new AbortController();
    socket.once("close", () => disconnect.abort());
    socket.setEncoding("utf8");
    socket.setTimeout(150_000, () => socket.destroy());
    socket.on("error", () => {});
    const read = (chunk: string) => {
      input += chunk;
      if (input.length > 4096) return void socket.destroy();
      const newline = input.indexOf("\n");
      if (newline < 0) return;
      // One request per connection.
      socket.off("data", read);
      let request: { workspaceId?: unknown; cwd?: unknown; expectedRoute?: unknown };
      try { request = JSON.parse(input.slice(0, newline)); } catch { return void socket.end(JSON.stringify({ error: "Invalid request." })); }
      if (!request || typeof request !== "object") return void socket.end(JSON.stringify({ error: "Invalid request." }));
      const { workspaceId, cwd } = request;
      if (typeof workspaceId !== "string" || !workspaceId || workspaceId.length > 200 || typeof cwd !== "string" || !cwd.startsWith("/")) {
        return void socket.end(JSON.stringify({ error: "Invalid request." }));
      }
      const route = expectedRouteSchema.optional().safeParse(request.expectedRoute);
      if (!route.success) return void socket.end(JSON.stringify({ error: "Invalid execution route." }));
      const protocol = route.data ? { capacityProtocol: 1 } : {};
      ensure({ workspaceId, cwd, ...(route.data && { expectedRoute: route.data }) }, disconnect.signal).then(
        () => socket.end(JSON.stringify({ ...protocol, ok: true })),
        (error: unknown) => socket.end(JSON.stringify({ ...protocol,
          error: error instanceof Error ? error.message : String(error), ...(error instanceof EnsureRetry && { retry: true }) })),
      );
    };
    socket.on("data", read);
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(own, () => resolve());
  });
  await chmod(own, 0o600);
  // Point the fixed name here, atomically, then drop sockets left by earlier instances: connections
  // they still serve are unaffected, and nothing new can reach them.
  // Older plugin instances do not publish the capacity socket. A new launcher
  // cannot accidentally send a route-sensitive request to an older instance.
  for (const alias of [path, capacityPath]) {
    const link = join(directory, `.${name}.link`);
    await symlink(name, link);
    await rename(link, alias);
  }
  for (const entry of await readdir(directory)) {
    if (/^ensure-[0-9a-f]{12}\.sock$/.test(entry) && entry !== name) await rm(join(directory, entry), { force: true });
  }
  return {
    path,
    capacityPath,
    owner: name,
    close: async () => {
      // Checked again right before removing, so a newer instance's link is very unlikely to be hit.
      for (const alias of [path, capacityPath]) {
        const ours = async () => await readlink(alias).catch(() => undefined) === name;
        if (await ours() && await ours()) await rm(alias, { force: true });
      }
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await rm(own, { force: true });
    },
  };
}
