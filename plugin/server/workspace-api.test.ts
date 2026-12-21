import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { compatibleWorkspaceApi, initialWorkspaceApi, levelForPeer, workspaceApi, workspaceApiHeader, supportedWorkspaceApis } from "../shared/contracts.js";

test("the plugin's workspace API level mirrors the Gateway's and accepts pre-handshake Gateways", () => {
  const source = readFileSync(new URL("../../internal/gateway/upstream.go", import.meta.url), "utf8");
  assert.equal(/workspaceAPIHeader\s*= "([^"]+)"/.exec(source)?.[1].toLowerCase(), workspaceApiHeader);
  assert.deepEqual(supportedWorkspaceApis, [Number(/initialWorkspaceAPI\s*= "(\d+)"/.exec(source)?.[1])]);
  assert.equal(compatibleWorkspaceApi(undefined), true);
  for (const level of supportedWorkspaceApis) assert.equal(compatibleWorkspaceApi(String(level)), true);
  assert.equal(workspaceApi, Math.max(...supportedWorkspaceApis));
  const launcher = readFileSync(new URL("../launcher/workspace-exec.mjs", import.meta.url), "utf8");
  assert.match(launcher, new RegExp(`const workspaceApi = ${workspaceApi};`));
  assert.match(launcher, new RegExp(`const supportedWorkspaceApis = \\[${supportedWorkspaceApis.join(", ")}\\];`));
  for (const value of ["1", "3", "", "x", ["2", "2"]]) assert.equal(compatibleWorkspaceApi(value), false, String(value));
});

test("the plugin starts at its oldest level and follows the levels the Gateway advertises", () => {
  assert.equal(initialWorkspaceApi, Math.min(...supportedWorkspaceApis));
  assert.equal(levelForPeer(undefined), 2);
  assert.equal(levelForPeer("2,3"), 2);
  assert.equal(levelForPeer("3"), undefined);
  assert.equal(levelForPeer(["2", "3"]), undefined);
});
