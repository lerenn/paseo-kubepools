import { execFile } from "node:child_process";
import type { Connection } from "../shared/settings.js";
import { buildWrap } from "./launch.js";

// Read the existing container only. Never start a replacement for a diagnostic.
export const memoryProbe = `cd /sys/fs/cgroup || exit 1
for key in current peak max; do
  if test -r "memory.$key" && read -r value < "memory.$key"; then echo "$key $value"; fi
done
if test -r memory.events; then grep "^oom " memory.events; grep "^oom_kill " memory.events; fi
exit 0`;

export function memorySummary(output: string) {
  const values = new Map<string, string>();
  for (const line of output.split("\n")) {
    const match = /^(current|peak|max|oom_kill|oom) (\d{1,20}|max)$/.exec(line);
    if (match && !values.has(match[1]) && (match[2] !== "max" || match[1] === "max")) values.set(match[1], match[2]);
  }
  return values.size ? "cgroup memory (bytes, cumulative event counts): " +
    [...values].map(([key, value]) => `${key}=${value}`).join(" ") : "memory counters unavailable";
}

export function readMemory(connection: Connection & { pool: string; cwd: string; privileged?: boolean }, workspaceId: string) {
  const [node, ...args] = buildWrap(connection, workspaceId, {
    cwd: connection.cwd, pool: connection.pool, privileged: connection.privileged, envNames: [], existingOnly: true,
  });
  return new Promise<string>(resolve => {
    const child = execFile(node, [...args, "/bin/sh", "-c", memoryProbe],
      { timeout: 5000, killSignal: "SIGKILL", maxBuffer: 4096 },
      (error, stdout) => resolve(memorySummary(error ? "" : stdout)));
    child.stdin?.end();
  });
}
