import { posix } from "node:path";
import type { PoolMounts } from "../shared/contracts.js";

// Adds what only the daemon knows to the controller's mount rows: the daemon-side path of each
// mount (the shared home is the daemon's home directory), and a group for optional mounts, by the
// harness whose configuration directory holds them.
export function withDaemonPaths(mounts: PoolMounts, home: string): PoolMounts {
  const harnessDirs = new Map<string, string>();
  for (const row of mounts.required) {
    if (row.kind === "session" && row.sandbox && row.group) harnessDirs.set(posix.dirname(row.sandbox), row.group);
  }
  const groupFor = (path: string) => [...harnessDirs].find(([dir]) => path === dir || path.startsWith(dir + "/"))?.[1] ?? "Other";
  return {
    ...mounts,
    required: mounts.required.map((row) => {
      switch (row.kind) {
        case "home": return { ...row, daemon: posix.join(home, row.homePath ?? "") };
        case "worktree": case "repository": case "source": return { ...row, daemon: row.sandbox ?? row.destination };
        case "session": return { ...row, daemon: "(kept per workspace)" };
        case "volume": return { ...row, daemon: "(cluster storage)" };
        case "slot": return { ...row, daemon: "(cluster storage) slots/<pod>" };
        // Older controllers send no kind: their rows keep the backend details.
        default: return row.kind ? { ...row, daemon: "—" } : row;
      }
    }),
    optional: mounts.optional.map((row) => ({ ...row, group: row.group ?? groupFor(row.mountPath) })),
  };
}
