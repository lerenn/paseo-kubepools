import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));
let builder;

function fixture(input) {
  if (!builder) {
    const directory = mkdtempSync(join(tmpdir(), "paseo-test-fixture-"));
    process.once("exit", () => rmSync(directory, { recursive: true, force: true }));
    builder = join(directory, "testfixture");
    execFileSync("go", ["build", "-o", builder, "./internal/testfixture"], { cwd: root, stdio: "inherit" });
  }
  return JSON.parse(execFileSync(builder, { input: JSON.stringify(input), encoding: "utf8" }));
}

export function buildPod(name, principal, poolName, pool, request, owner) {
  return fixture({ name, principal, poolName, pool, request, owner });
}

export function validatePool(poolName, pool) {
  return fixture({ poolName, pool });
}

// Keep the digest stable across generations of the controller.
export function workspaceName(principal, workspace, instance) {
  const digest = createHash("sha256").update(JSON.stringify([instance, principal, workspace])).digest("hex");
  return "workspace-" + digest.slice(0, 32);
}

// Mirror Gateway WorkspaceKey and WorkspacePath. A pool alias is part of the
// controller key, while lifecycle events retain the original workspace digest.
export function mappedWorkspace(principal, workspace, alias) {
  const pair = (a, b) => createHash("sha256").update(JSON.stringify([a, b])).digest("hex");
  return `gw-${pair(pair(principal, workspace), alias)}`;
}
