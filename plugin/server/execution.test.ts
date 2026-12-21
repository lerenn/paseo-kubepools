import assert from "node:assert/strict";
import { test } from "node:test";
import { executionPool } from "../shared/contracts.js";
import { executionPools } from "../shared/execution.js";

test("Execution uses each backend's cluster display name and preserves privilege", () => {
  const pools = [
    { id: "standard", label: "Standard", privileged: false, clusterDisplayName: "Standard Demo" },
    { id: "docker", label: "Docker (privileged)", privileged: true, clusterDisplayName: "Docker Demo" },
  ].map((pool) => executionPool.parse(pool));
  assert.deepEqual(executionPools(pools), [
    { id: "standard", label: "Standard", privileged: false, description: "Runs on Standard Demo Kubernetes cluster" },
    { id: "docker", label: "Docker", privileged: true, description: "Runs on Docker Demo Kubernetes cluster" },
  ]);
  assert.equal(pools[1].label, "Docker (privileged)");
});

test("Execution falls back to generic copy with older Gateways or invalid display metadata", () => {
  for (const clusterDisplayName of [undefined, "https://private.example.test"]) {
    const pool = executionPool.parse({ id: "standard", label: "Standard", privileged: false, clusterDisplayName });
    assert.equal(executionPools([pool])[0].description, "Runs on a Kubernetes cluster");
  }
});

test("Execution shows a pool's description before where it runs", () => {
  const pools = [
    { id: "standard", label: "Pod", description: "A plain workspace pod", privileged: false, clusterDisplayName: "Demo" },
    { id: "dagger", label: "Dagger", description: "  Builds with a Dagger engine  ", privileged: false },
    { id: "odd", label: "Odd", description: "two\nlines", privileged: false },
  ].map((pool) => executionPool.parse(pool));
  assert.deepEqual(executionPools(pools).map(({ description }) => description), [
    "A plain workspace pod · Runs on Demo Kubernetes cluster",
    "Builds with a Dagger engine · Runs on a Kubernetes cluster",
    "Runs on a Kubernetes cluster",
  ]);
});
