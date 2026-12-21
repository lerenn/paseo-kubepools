import { readFileSync } from "node:fs";
import { connect } from "node:http2";
import { createServer, type Socket } from "node:net";
import { setTimeout as delay } from "node:timers/promises";
import { compatibleWorkspaceApi, initialWorkspaceApi, maxPortForwards, workspaceApiHeader } from "../shared/contracts.js";
import type { Connection } from "../shared/settings.js";

export const forwardHost = "127.0.0.1";
type RequestedPort = { podPort: number; hostPort?: number };
type Mapping = { host: typeof forwardHost; podPort: number; hostPort: number };
type Route = Connection & { pool?: string; privileged?: boolean };
type ResolveRoute = () => Promise<Route>;
type Listener = { mapping: Mapping; close(): Promise<void>; activate(): void };

function tunnel(socket: Socket, route: Route, workspaceId: string, port: number, timeout: number): Promise<boolean> {
  const token = readFileSync(route.tokenFile, "utf8").trim();
  const session = connect(route.controllerUrl, {
    ca: route.caFile ? readFileSync(route.caFile) : undefined,
    rejectUnauthorized: true,
  });
  return new Promise((resolve) => {
    let attached = false;
    let retry = true;
    let finished = false;
    const finish = () => {
      if (finished) return;
      finished = true;
      clearTimeout(timer);
      socket.off("close", finish);
      session.destroy();
      if (attached && stream.readableEnded) socket.destroySoon();
      else if (attached || !retry) socket.destroy();
      resolve(retry && !attached);
    };
    const timer = setTimeout(finish, timeout);
    socket.once("close", finish);
    session.on("error", finish);
    session.once("close", finish);
    const stream = session.request({
      ":method": "POST",
      ":path": `/v1/gateway/sandboxes/${encodeURIComponent(workspaceId)}/port-forward/${port}`,
      authorization: `Bearer ${token}`,
      [workspaceApiHeader]: String(initialWorkspaceApi),
      "content-type": "application/octet-stream",
      ...(route.pool && { "x-paseo-sandbox-profile": route.pool }),
      ...(route.privileged !== undefined && { "x-paseo-sandbox-privileged": String(route.privileged) }),
    });
    stream.on("error", finish);
    stream.once("close", finish);
    stream.once("response", (headers) => {
      const status = headers[":status"];
      if (status !== 200 || !compatibleWorkspaceApi(headers[workspaceApiHeader])) {
        retry = status === 409 || status === 502 || status === 503 || status === 504;
        finish();
        return;
      }
      attached = true;
      clearTimeout(timer);
      socket.pipe(stream);
      stream.pipe(socket);
    });
  });
}

async function serve(socket: Socket, resolveRoute: ResolveRoute, workspaceId: string, port: number) {
  // A new connection can wait for a replacement pod. Never replay a connection
  // once its bytes may have reached the previous pod.
  const deadline = Date.now() + 30_000;
  try {
    const route = await resolveRoute();
    while (!socket.destroyed && Date.now() < deadline) {
      if (!await tunnel(socket, route, workspaceId, port, Math.min(12_000, deadline - Date.now()))) return;
      if (!socket.destroyed) await delay(500, undefined, { ref: false });
    }
  } catch {
    socket.destroy();
    return;
  }
  socket.destroy();
}

async function listen(workspaceId: string, request: RequestedPort, resolveRoute: ResolveRoute): Promise<Listener> {
  const sockets = new Set<Socket>();
  let active = false;
  const server = createServer({ allowHalfOpen: true, pauseOnConnect: true }, (socket) => {
    if (!active) {
      socket.destroy();
      return;
    }
    sockets.add(socket);
    socket.once("close", () => sockets.delete(socket));
    socket.on("error", () => socket.destroy());
    void serve(socket, resolveRoute, workspaceId, request.podPort).catch(() => socket.destroy());
  });
  server.maxConnections = 64;
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen({ host: forwardHost, port: request.hostPort ?? 0, exclusive: true }, () => {
      server.off("error", reject);
      resolve();
    });
  });
  server.unref();
  const { port } = server.address() as { port: number };
  let closing: Promise<void> | undefined;
  return {
    mapping: { host: forwardHost, podPort: request.podPort, hostPort: port },
    activate() { active = true; },
    close() {
      active = false;
      for (const socket of sockets) socket.destroy();
      return closing ??= new Promise<void>((resolve) => server.close(() => resolve()));
    },
  };
}

export function createPortForwards() {
  type Workspace = { listeners: Map<number, Listener>; staged: Set<Promise<Listener>>; configuring: boolean };
  const workspaces = new Map<string, Workspace>();
  let closed = false;

  async function stop(workspaceId: string) {
    const workspace = workspaces.get(workspaceId);
    workspaces.delete(workspaceId);
    if (workspace) {
      await Promise.all([
        ...[...workspace.listeners.values()].map((listener) => listener.close()),
        ...[...workspace.staged].map((binding) => binding.then((listener) => listener.close(), () => undefined)),
      ]);
    }
  }

  function list(workspaceId: string): Mapping[] {
    return [...(workspaces.get(workspaceId)?.listeners.values() ?? [])].map(({ mapping }) => mapping);
  }

  async function configure(workspaceId: string, ports: RequestedPort[], resolveRoute: ResolveRoute): Promise<Mapping[]> {
    if (closed) throw new Error("KubePools is shutting down.");
    const workspace = workspaces.get(workspaceId) ?? { listeners: new Map<number, Listener>(), staged: new Set<Promise<Listener>>(), configuring: false };
    if (workspace.configuring) throw new Error("Port forwarding is already being configured for this workspace.");
    workspace.configuring = true;
    workspaces.set(workspaceId, workspace);
    const next = new Map<number, Listener>();
    const created: Listener[] = [];
    const assertCurrent = () => {
      if (workspaces.get(workspaceId) !== workspace) throw new Error("The workspace stopped during port forwarding setup.");
    };
    try {
      await resolveRoute();
      assertCurrent();
      for (const port of ports) {
        const existing = workspace.listeners.get(port.podPort);
        if (existing && (port.hostPort === undefined || existing.mapping.hostPort === port.hostPort)) {
          next.set(port.podPort, existing);
          continue;
        }
        const binding = listen(workspaceId, port, resolveRoute);
        workspace.staged.add(binding);
        const listener = await binding;
        created.push(listener);
        assertCurrent();
        next.set(port.podPort, listener);
      }
    } catch (error) {
      await Promise.all(created.map((listener) => listener.close()));
      throw error;
    } finally {
      workspace.staged.clear();
      workspace.configuring = false;
      if (!workspace.listeners.size && workspaces.get(workspaceId) === workspace) workspaces.delete(workspaceId);
    }
    const removed = [...workspace.listeners].filter(([port, listener]) => next.get(port) !== listener);
    workspace.listeners = next;
    if (next.size) workspaces.set(workspaceId, workspace);
    else workspaces.delete(workspaceId);
    for (const listener of created) listener.activate();
    await Promise.all(removed.map(([, listener]) => listener.close()));
    if (next.size) assertCurrent();
    return [...next.values()].map(({ mapping }) => mapping);
  }

  return {
    list,
    configure,
    async add(workspaceId: string, podPort: number, resolveRoute: ResolveRoute): Promise<Mapping> {
      const current = list(workspaceId);
      const existing = current.find((mapping) => mapping.podPort === podPort);
      if (!existing && current.length >= maxPortForwards) {
        throw new Error(`A workspace can have at most ${maxPortForwards} forwarded ports.`);
      }
      const ports = existing ? current : [...current, { podPort }];
      const mappings = await configure(workspaceId, ports, resolveRoute);
      return mappings.find((mapping) => mapping.podPort === podPort)!;
    },
    async remove(workspaceId: string, podPort: number, resolveRoute: ResolveRoute): Promise<boolean> {
      const current = list(workspaceId);
      const remaining = current.filter((mapping) => mapping.podPort !== podPort);
      await configure(workspaceId, remaining, resolveRoute);
      return remaining.length !== current.length;
    },
    stop,
    async dispose() {
      closed = true;
      await Promise.all([...workspaces.keys()].map(stop));
    },
  };
}
