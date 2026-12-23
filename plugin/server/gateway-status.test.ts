import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { test } from "node:test";

test("Gateway status distinguishes temporary transport failures from auth, version and backend failures", async (t) => {
  let respond: (request: EventEmitter, response: (value: EventEmitter) => void) => void;
  t.mock.module("node:https", { namedExports: {
    request: (_url: URL, _options: unknown, response: (value: EventEmitter) => void) => {
      const request = new EventEmitter();
      return Object.assign(request, {
        end: () => queueMicrotask(() => respond(request, response)),
        destroy: () => {},
      });
    },
  } });
  const { ensureInstance, InstanceWriterBlocked, call, badgeInventory, ControllerError, GatewayUnavailable, getInstanceProgress } = await import("./controller.js");
  const connection = {
    controllerUrl: "https://gateway",
    tokenFile: new URL("./gateway-status.test.ts", import.meta.url).pathname,
    caFile: "",
  };
  const read = () => call(connection, "GET", "/v1/sandboxes/workspace", undefined, 400);

  for (const [statusCode, headers, body, temporary, previousController = false] of [
    [502, {}, "<html>Bad gateway</html>", true],
    [503, {}, "<html>Unavailable</html>", true],
    [504, {}, "<html>Timeout</html>", true],
    [503, { "x-paseo-rollout-retry": "1" }, '{"error":"Gateway is draining."}', true],
    [503, { "x-paseo-rollout-retry": "1" },
      '{"error":"This workspace is still running a command on the previous controller. Retry shortly."}', true, true],
    [503, {}, '{"error":"Check backend and storage availability."}', false],
    [502, {}, '{"error":"Controller API mismatch."}', false],
    [403, {}, '{"error":"Forbidden"}', false],
    [401, {}, '{"error":"Authentication required."}', false],
  ] as const) {
    respond = (_request, onResponse) => {
      const response = Object.assign(new EventEmitter(), {
        statusCode,
        headers: { ...(body.startsWith("{") && { "x-paseo-sandbox-api": "2" }), ...headers },
      });
      onResponse(response);
      response.emit("data", Buffer.from(body));
      response.emit("end");
    };
    await assert.rejects(read(), (error) =>
      error instanceof ControllerError && error.status === statusCode &&
      (error instanceof GatewayUnavailable) === temporary &&
      (error instanceof GatewayUnavailable ? error.previousController === previousController : !previousController));
    if (previousController) {
      const refusal = respond;
      let requests = 0;
      respond = (request, onResponse) => {
        assert.equal(++requests, 1, "the badge should poll again rather than retry within its RPC");
        refusal(request, onResponse);
      };
      await assert.rejects(getInstanceProgress(connection, "workspace"),
        (error) => error instanceof GatewayUnavailable && error.previousController);
      assert.equal(requests, 1);
      requests = 0;
      await assert.rejects(badgeInventory(connection, ["workspace"]),
        (error) => error instanceof GatewayUnavailable && error.previousController);
      assert.equal(requests, 1, "inventory cannot replay IDs after a leadership change");
    }
  }

  for (const [code, temporary] of [["ECONNRESET", true], ["CERT_HAS_EXPIRED", false], ["ENOTFOUND", false]] as const) {
    respond = (request) => request.emit("error", Object.assign(new Error(code), { code }));
    await assert.rejects(read(), (error) => error instanceof ControllerError && (error instanceof GatewayUnavailable) === temporary);
  }

  respond = (_request, onResponse) => {
    const response = Object.assign(new EventEmitter(), { statusCode: 200, headers: { "x-paseo-sandbox-api": "2" } });
    onResponse(response);
    response.emit("data", Buffer.from(JSON.stringify({ sandbox: { deleting: true, stuckTerminatingSeconds: 700 } })));
    response.emit("end");
  };
  await assert.rejects(ensureInstance({ ...connection, pool: "test" }, "workspace",
    { root: "/work", gitDir: null, git: { layout: "none" } }, { timeoutMs: 500 }), InstanceWriterBlocked);

  respond = (request) => request.emit("timeout");
  await assert.rejects(read(), GatewayUnavailable);
});
