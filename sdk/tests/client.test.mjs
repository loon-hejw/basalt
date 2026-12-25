import test from "node:test";
import assert from "node:assert/strict";
import { Client, APIError } from "../typescript/dist/index.js";

const id = "a".repeat(24);
const mockClient = (fn, token = "token") => new Client("https://controller.test", token, fn);

test("lost process start is never replayed and output resumes at the first retained byte", async () => {
  let calls = 0;
  await assert.rejects(mockClient(async () => { calls++; throw Error("closed"); }).startProcess(id, ["sh"]), e => e instanceof APIError && e.outcomeUnknown);
  assert.equal(calls, 1);
  const page = {process_id: id, state: "exited", exit_code: 1, error: "cleanup failed",
    earliest: 9, end: 11, next: 11, truncated: true, frames: [{channel: "stderr", offset: 9, data: "AP8="}]};
  const client = mockClient(async () => Response.json(page));
  const out = await client.processOutput(id, id);
  assert.deepEqual([...out.frames[0].data], [0, 255]); assert.equal(out.error, "cleanup failed");
  page.frames[0].offset++;
  await assert.rejects(client.processOutput(id, id), /invalid process output frame/);
});

test("fork sends the caller's retry key and a bounded request", async () => {
  const client = mockClient(async (url, init) => {
    assert.equal(url, `https://controller.test/v1/sandboxes/${id}/fork`);
    assert.equal(init.headers.get("Idempotency-Key"), "batch");
    assert.deepEqual(JSON.parse(init.body), { count: 2 });
    assert.ok(init.signal instanceof AbortSignal);
    return Response.json({children: [id]});
  });
  assert.deepEqual(await client.fork(id, 2, "batch"), {children: [id]});
});

test("stream decodes channel data and distinguishes a missing result", async () => {
  const frames = [{channel: "stderr", data: "aGk="}, {channel: "result", result: {exit_code: 9}}];
  const client = mockClient(async () => new Response(frames.map(f => JSON.stringify(f) + "\n").join("")));
  const output = [];
  const result = await client.execStream(id, ["tool"], (ch, b) => output.push([ch, new TextDecoder().decode(b)]));
  assert.equal(result.exit_code, 9); assert.deepEqual(output, [["stderr", "hi"]]);
  frames[1].result = null;
  await assert.rejects(client.execStream(id, ["tool"], () => {}), e => e instanceof APIError && e.outcomeUnknown);
});

test("disconnect during streaming reports an unknown command outcome", async () => {
  const response = new Response(new ReadableStream({ start(c) { c.error(new TypeError("closed connection")); } }));
  await assert.rejects(mockClient(async () => response).execStream(id, ["work"], () => {}), e => e instanceof APIError && e.outcomeUnknown);
});

test("invalid base64 is an unknown execution outcome", async () => {
  for (const data of [null, "%", 42]) {
    const client = mockClient(async () => new Response(JSON.stringify({channel: "stdout", data}) + "\n"));
    await assert.rejects(client.execStream(id, ["work"], () => assert.fail("invalid output")), e => e instanceof APIError && e.outcomeUnknown);
  }
});

test("claim source, conflict reports and error response headers", async () => {
  const calls = [], replies = [
    Response.json({id}, {headers: {"X-Basalt-Claim": "warm"}}),
    Response.json({status: "conflict"}, {status: 409}),
    new Response("Unavailable", {status: 503, headers: {"Retry-After": "3"}}),
  ];
  const client = mockClient(async (url, init) => { calls.push([url, init]); return replies.shift(); }, "test");
  assert.deepEqual(await client.claimWithInfo("python", "project", "batch"), {task: {id}, source: "warm"});
  assert.equal(calls[0][0], "https://controller.test/v1/sandboxclaims");
  assert.equal(calls[0][1].headers.get("Authorization"), "Bearer test");
  assert.equal(calls[0][1].headers.get("Idempotency-Key"), "batch");
  assert.deepEqual(JSON.parse(calls[0][1].body), {template: "python", workspace_id: "project"});
  assert.deepEqual(await client.merge(id), {status: "conflict"});
  await assert.rejects(client.get(id), e => e instanceof APIError && e.message.includes("503") && e.retryAfter === "3");
  assert.equal(calls.length, 3);
});

test("exec options, paginated resources and nodes use v1 wire formats", async () => {
  const calls = [];
  const client = mockClient(async (url, init) => {
    const cmd = JSON.parse(init.body ?? "{}"); calls.push(cmd);
    if (cmd.op === "exec") return init.headers.get("Accept").endsWith("ndjson") ? new Response('{"channel":"result","result":{"exit_code":0}}\n') : Response.json({exit_code: 0});
    if (url.endsWith("/nodes")) return Response.json([{id: "node-a"}]);
    return Response.json({data: Buffer.from(JSON.stringify(cmd.op === "execution_log" ? {exit_code: 2} : {entries: [], next: "more"})).toString("base64")});
  }, "test");
  const opts = {timeoutSeconds: 2, env: ["A=1"], workingDir: "/workspace"};
  await client.exec(id, ["tool"], opts); await client.execStream(id, ["tool"], () => {}, opts);
  for (const cmd of calls) assert.deepEqual(cmd, {op: "exec", args: ["tool"], timeout_seconds: 2, env: ["A=1"], working_dir: "/workspace"});
  assert.equal((await client.workspaceTree(id, "src", "a")).next, "more");
  assert.deepEqual(calls.at(-1), {op: "workspace_tree", path: "src", cursor: "a"});
  assert.deepEqual((await client.executionLogs(id)).entries, []);
  assert.equal((await client.executionLog(id, id)).exit_code, 2);
  assert.deepEqual(await client.listNodes(), [{id: "node-a"}]);
});

test("pause, resume, and usage use v1 endpoints", async () => {
  const seen = [];
  const client = mockClient(async (url, init) => {
    seen.push([init.method, url, init.body ? JSON.parse(init.body) : null]);
    return Response.json(url.includes("/v1/usage") ? {tenant: "acme", owner: "user", items: []} : {id, state: "paused"});
  }, "test");
  assert.equal((await client.pause(id)).state, "paused");
  assert.equal((await client.resume(id, true)).id, id);
  assert.equal((await client.usage({from: "2026-12-01T00:00:00Z", limit: 10})).tenant, "acme");
  assert.deepEqual(seen.slice(0, 2), [["POST", `https://controller.test/v1/sandboxes/${id}/pause`, null],
    ["POST", `https://controller.test/v1/sandboxes/${id}/resume`, {allow_disk_fallback: true}]]);
  assert.ok(seen[2][0] === "GET" && seen[2][1].includes("/v1/usage?") && seen[2][1].includes("limit=10"));
});

test("checkpoints, rewind, memory fork, and local client transport", async () => {
  const cp = "111111111111111111111111", seen = [];
  const transport = async (url, init) => {
    seen.push([init.method, url, init.body ? JSON.parse(init.body) : null]);
    if (url.endsWith("/checkpoints")) return Response.json(init.method === "GET"
      ? [{id: cp, sandbox_id: id, generation: cp}] : {id: cp, sandbox_id: id, name: "snap1", generation: cp});
    return Response.json(url.endsWith("/fork") ? {children: [cp]} : {id, state: "running"});
  };
  const client = mockClient(transport, "test");
  assert.equal((await client.checkpoint(id, "snap1")).id, cp);
  assert.equal((await client.listCheckpoints(id)).length, 1);
  assert.equal((await client.rewind(id, cp)).state, "running");
  assert.deepEqual((await client.fork(id, 2, "k1", {fromCheckpoint: cp, mode: "memory"})).children, [cp]);
  assert.deepEqual(seen.slice(0, 4), [
    ["POST", `https://controller.test/v1/sandboxes/${id}/checkpoints`, {name: "snap1"}],
    ["GET", `https://controller.test/v1/sandboxes/${id}/checkpoints`, null],
    ["POST", `https://controller.test/v1/sandboxes/${id}/rewind`, {checkpoint_id: cp}],
    ["POST", `https://controller.test/v1/sandboxes/${id}/fork`, {count: 2, from_checkpoint: cp, mode: "memory"}],
  ]);
  assert.equal((await Client.local({socketPath: "/tmp/test-basalt.sock", transport}).listCheckpoints(id))[0].id, cp);
  assert.equal(seen[4][1], `http://localhost/v1/sandboxes/${id}/checkpoints`);
  await client.runCode(id, "console.log(42)", {language: "node", timeoutSeconds: 15});
  assert.deepEqual(seen[5][2], {op: "exec", args: ["node", "-e", "console.log(42)"], timeout_seconds: 15});
});

test("loopback http, BrowserSession, and RolloutPool work end-to-end", async () => {
  const { BrowserSession, RolloutPool, publishCheckpoint, cloneCheckpoint } = await import("../typescript/dist/index.js");
  assert.doesNotThrow(() => new Client("http://127.0.0.1:8080"));
  assert.throws(() => new Client("http://example.com"), TypeError);

  const id = "aaaaaaaaaaaaaaaaaaaaaaaa", cp = "111111111111111111111111", batch = "222222222222222222222222";
  const seen = [];
  const transport = async (url, init) => {
    seen.push([init.method, String(url), init.body ? JSON.parse(init.body) : null]);
    if (String(url).endsWith("/preview/9222")) return Response.json({ url: "https://ctl/p/9222/", cdp_http_url: "https://cdp.test", cdp_ws_url: "wss://cdp.test" });
    if (String(url).endsWith("/preview/6080")) return Response.json({ url: "https://ctl/p/6080/" });
    if (String(url).endsWith("/publish")) return Response.json({ checkpoint_id: cp, published: true });
    if (String(url).endsWith("/clone")) return Response.json({ id: batch, checkpoint_id: cp, state: "ready", children: [id] }, { status: 201 });
    if (String(url).endsWith("/exec")) return Response.json({ batch_id: batch, results: { [id]: { exit_code: 0, stdout: "ok\n" } } });
    if (init.method === "DELETE" && String(url).endsWith("/rollouts/" + batch)) return new Response(null, { status: 204 });
    return Response.json({ id: batch, checkpoint_id: cp, state: "ready", children: [id] });
  };

  const client = new Client("https://controller.test", "secret-tok", transport);
  const bs = new BrowserSession(client, id);
  const opts = await bs.cdpConnectOptions();
  assert.equal(opts.endpointURL, "https://cdp.test");
  assert.equal(opts.headers.Authorization, "Bearer secret-tok");
  assert.equal(await bs.liveViewUrl(), "https://ctl/p/6080/");

  const pub = await publishCheckpoint(client, cp);
  assert.equal(pub.published, true);
  const pool = await cloneCheckpoint(client, cp, 1, 60, "rk-ts");
  assert.ok(pool instanceof RolloutPool);
  assert.equal((await pool.status()).state, "ready");
  const execRes = await pool.execBatch({ args: ["echo", "ok"] });
  assert.equal(execRes.results[id].exit_code, 0);
  await pool.destroy();
  assert.equal(seen[seen.length - 1][0], "DELETE");
  assert.equal(seen[seen.length - 1][1], `https://controller.test/v1/rollouts/${batch}`);
});
