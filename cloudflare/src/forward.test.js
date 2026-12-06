import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { test } from "node:test";
import {
  APP_PORT,
  ENV_FINGERPRINT_KEY,
  INACTIVITY_TIMEOUT_MS,
  INSTANCE_NAME,
  PROBE_ATTEMPTS,
  READY_DEADLINE_MS,
  RETRY_AFTER_SECONDS,
  START_COMMAND,
  awaitInstance,
  containerEnv,
  containerEnvFingerprint,
  containerNotReadyError,
  containerRequest,
  ensureContainerStarted,
  notReadyResponse,
  residentStub,
  startupFailureResponse,
  waitForPort,
} from "./forward.js";

test("forwards to port 8080 and copies env strings unchanged", () => {
  assert.equal(APP_PORT, 8080);
  const sql = "postgres://user:secret@ep-prod.neon.tech/needtoken";
  const env = containerEnv({
    SQL_DSN: sql,
    SESSION_SECRET: "existing-session",
    CRYPTO_SECRET: "existing-crypto",
    REDIS_CONN_STRING: "rediss://existing.upstash.io",
    REDIS_KEY_PREFIX: "",
    NEEDTOKEN_API: { getByName() {} },
  });
  assert.deepEqual(env, {
    SQL_DSN: sql,
    SESSION_SECRET: "existing-session",
    CRYPTO_SECRET: "existing-crypto",
    REDIS_CONN_STRING: "rediss://existing.upstash.io",
    REDIS_KEY_PREFIX: "",
    PORT: "8080",
  });
  assert.equal(Object.hasOwn(env, "OPS_WRITES_ENABLED"), false);
});

test("sets PORT to 8080 and does not add a redis prefix", () => {
  const env = containerEnv({ SQL_DSN: "postgres://db.internal/app", PORT: "3000" });
  assert.deepEqual(env, { SQL_DSN: "postgres://db.internal/app", PORT: "8080" });
});

test("container request keeps the body and drops host", () => {
  const request = new Request("https://needtoken-api.workers.dev/v1/chat/completions", {
    method: "POST",
    headers: { host: "needtoken-api.workers.dev", "content-type": "application/json" },
    body: '{"n":1}',
  });
  const forwarded = containerRequest(request);
  assert.equal(forwarded.url, "http://container/v1/chat/completions");
  assert.equal(forwarded.headers.get("host"), null);
  assert.equal(forwarded.headers.get("content-type"), "application/json");
  assert.equal(forwarded.method, "POST");
});

test("waitForPort accepts the first response and retries a closed port", async () => {
  let calls = 0;
  await waitForPort(
    async () => {
      calls += 1;
      if (calls < 2) {
        throw new Error("ECONNREFUSED");
      }
      return { body: { cancel() {} } };
    },
    async () => {},
    3,
  );
  assert.equal(calls, 2);
});

test("a closed port is a retryable 503 and not an application 500", async () => {
  await assert.rejects(
    () => waitForPort(async () => {
      throw new Error("container did not become ready on port 8080");
    }, async () => {}, PROBE_ATTEMPTS),
    (error) => error.name === "ContainerNotReadyError",
  );
  const response = notReadyResponse();
  assert.equal(response.status, 503);
  assert.equal(response.headers.get("retry-after"), String(RETRY_AFTER_SECONDS));
  assert.equal(await response.text(), "container did not become ready on port 8080");
  assert.equal(startupFailureResponse(containerNotReadyError()).status, 503);
  assert.equal(startupFailureResponse(new Error("application failed")), undefined);
  assert.equal(PROBE_ATTEMPTS, 1);
  assert.ok(READY_DEADLINE_MS >= 3 * 60 * 1000);
  assert.ok(READY_DEADLINE_MS < 15 * 60 * 1000);
});

test("wrangler config builds the production Dockerfile in APAC", () => {
  const text = readFileSync(new URL("../wrangler.jsonc", import.meta.url), "utf8");
  const json = JSON.parse(text.replace(/^\s*\/\/.*$/gm, ""));
  assert.equal(json.name, "needtoken-api");
  assert.equal(json.workers_dev, false);
  assert.deepEqual(json.triggers.crons, ["* * * * *"]);
  assert.equal(json.preview_urls, false);
  assert.equal(json.routes, undefined);
  assert.equal(json.route, undefined);
  assert.equal(json.vars, undefined);
  assert.equal(json.observability.enabled, true);
  assert.equal(text.includes("needtoken.ai"), false);
  assert.equal(text.includes("-staging"), false);
  const serialized = JSON.stringify(json);
  for (const key of ["SESSION_COOKIE_TRUSTED_URL", "NEWAPI_BASE_URL", "GLUE_PUBLIC_URL"]) {
    assert.equal(serialized.includes(key), false);
  }
  const container = json.containers[0];
  assert.equal(container.scheduling_policy, "default");
  assert.equal(container.max_instances, 2);
  assert.equal(container.instance_type, "basic");
  assert.equal(container.image, "../Dockerfile");
  assert.equal(container.image_build_context, "..");
  assert.equal(container.image_vars, undefined);
  assert.deepEqual(container.constraints.regions, ["APAC"]);
  assert.equal(container.rollout_step_percentage, 100);
  assert.equal(container.rollout_active_grace_period, 0);
  assert.equal(json.migrations, undefined);
});

test("only instance-0 is addressed and sleep is the 6 hour maximum", () => {
  const names = [];
  const stub = residentStub({
    getByName(name) {
      names.push(name);
      return { name };
    },
  });
  assert.equal(INSTANCE_NAME, "instance-0");
  assert.deepEqual(names, ["instance-0"]);
  assert.equal(stub.name, "instance-0");
  assert.equal(INACTIVITY_TIMEOUT_MS, 6 * 60 * 60 * 1000);
  const worker = readFileSync(new URL("./index.js", import.meta.url), "utf8");
  const forward = readFileSync(new URL("./forward.js", import.meta.url), "utf8");
  assert.equal(worker.includes("instance-1"), false);
  assert.equal(worker.includes("getByName"), false);
  assert.equal(forward.includes("instance-1"), false);
  assert.equal(forward.includes("getByName(\""), false);
  assert.equal((worker.match(/residentStub\(/g) || []).length, 2);
});

test("cron retries the same instance and does not retry an application 500", async () => {
  const names = [];
  let calls = 0;
  const ready = await awaitInstance(
    async () => {
      calls += 1;
      names.push(INSTANCE_NAME);
      return new Response(null, { status: calls < 3 ? 503 : 200 });
    },
    async () => {},
    60_000,
  );
  assert.equal(ready.status, 200);
  assert.deepEqual(names, ["instance-0", "instance-0", "instance-0"]);

  let now = 0;
  let failures = 0;
  const exhausted = await awaitInstance(
    async () => {
      failures += 1;
      return new Response(null, { status: 503 });
    },
    async (ms) => {
      now += ms;
    },
    10_000,
    () => now,
  );
  assert.equal(exhausted.status, 503);
  assert.equal(failures, 3);

  let applicationCalls = 0;
  const application = await awaitInstance(
    async () => {
      applicationCalls += 1;
      return new Response(null, { status: 500 });
    },
    async () => {
      throw new Error("should not wait");
    },
  );
  assert.equal(application.status, 500);
  assert.equal(applicationCalls, 1);
});

const CANARY_PASSWORD = "synthetic-canary-password";

test("container starts via local redis entrypoint bundled in Dockerfile", () => {
  assert.deepEqual(START_COMMAND, [
    "/usr/local/bin/cloudflare-entrypoint.sh",
    "/new-api",
  ]);
  const worker = readFileSync(new URL("./index.js", import.meta.url), "utf8");
  assert.equal(worker.includes("entrypoint: START_COMMAND"), true);
  assert.equal(worker.includes("enableInternet: true"), true);
  assert.equal(worker.includes("ensureContainerStarted("), true);
  assert.equal(worker.includes("destroy("), false);
  assert.equal(worker.includes("console.log(this.env"), false);

  const entrypointUrl = new URL("../container-entrypoint.sh", import.meta.url);
  assert.equal(existsSync(entrypointUrl), true);
  const script = readFileSync(entrypointUrl, "utf8");
  assert.match(script, /redis-server/);
  assert.match(script, /--bind 127\.0\.0\.1/);
  assert.match(script, /--maxmemory 64mb/);
  assert.match(script, /export REDIS_CONN_STRING="redis:\/\/127\.0\.0\.1:6379\/0"/);
  assert.match(script, /export REDIS_POOL_SIZE="16"/);

  const dockerfile = readFileSync(new URL("../../Dockerfile", import.meta.url), "utf8");
  assert.match(dockerfile, /\bredis-server\b/);
  assert.match(
    dockerfile,
    /COPY cloudflare\/container-entrypoint\.sh \/usr\/local\/bin\/cloudflare-entrypoint\.sh/,
  );
});

test("containerEnvFingerprint is stable across key order and hashes without plaintext", async () => {
  const a = await containerEnvFingerprint({ NEEDTOKEN_LINKING_SECRET: CANARY_PASSWORD, SQL_DSN: "postgres://db/a", NEEDTOKEN_API: { getByName() {} } });
  const b = await containerEnvFingerprint({ SQL_DSN: "postgres://db/a", NEEDTOKEN_LINKING_SECRET: CANARY_PASSWORD });
  const c = await containerEnvFingerprint({ SQL_DSN: "postgres://db/a", NEEDTOKEN_LINKING_SECRET: "rotated-secret" });
  assert.equal(a, b);
  assert.notEqual(a, c);
  assert.match(a, /^[0-9a-f]{64}$/);
  assert.equal(a.includes(CANARY_PASSWORD), false);
});

test("ensureContainerStarted destroys and restarts a running container only when env changes", async () => {
  const store = new Map();
  const storage = {
    async get(k) { return store.get(k); },
    async put(k, v) { store.set(k, v); },
  };
  const events = [];
  const container = {
    running: false,
    async destroy(reason) {
      events.push(["destroy", reason]);
      this.running = false;
    },
  };
  const startFn = (env) => {
    events.push(["start", env.NEEDTOKEN_LINKING_SECRET]);
    container.running = true;
  };

  const first = await ensureContainerStarted(container, storage, { NEEDTOKEN_LINKING_SECRET: "s1" }, startFn);
  assert.equal(first.started, true);
  assert.equal(first.restarted, false);
  assert.deepEqual(events, [["start", "s1"]]);
  assert.match(store.get(ENV_FINGERPRINT_KEY), /^[0-9a-f]{64}$/);
  assert.equal(store.get(ENV_FINGERPRINT_KEY).includes("s1"), false);

  // Same env after DO isolate reload: stays running without destroy.
  const steady = await ensureContainerStarted(container, storage, { NEEDTOKEN_LINKING_SECRET: "s1" }, startFn);
  assert.equal(steady.started, false);
  assert.equal(steady.restarted, false);
  assert.deepEqual(events, [["start", "s1"]]);

  // Updated secret while container is running: destroys once and restarts with new env.
  const rotated = await ensureContainerStarted(container, storage, { NEEDTOKEN_LINKING_SECRET: "s2" }, startFn, first.fingerprint);
  assert.equal(rotated.started, true);
  assert.equal(rotated.restarted, true);
  assert.equal(store.get(ENV_FINGERPRINT_KEY), rotated.fingerprint);
  assert.deepEqual(events, [
    ["start", "s1"],
    ["destroy", "env_changed"],
    ["start", "s2"],
  ]);
});
