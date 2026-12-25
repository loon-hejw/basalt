import {checkedOffset, connectProcess, decodeProcessPage} from "./process.js";
import type {ProcessInfo} from "./process.js";
import {createUnixFetch, defaultLocalSocketPath} from "./local.js";
export type {ProcessAttachment, ProcessInfo, ProcessPage} from "./process.js";

export interface SandboxSpec {
  kind?: "session" | "job" | "stage"; driver?: "container" | "microvm" | "native";
  image?: string; storage?: string; arch?: string; working_dir?: string; network?: "none" | "egress";
  writable_root?: boolean; allow_package_install?: boolean; cpus?: number; memory_mib?: number; disk_gib?: number;
  hard_disk_quota?: boolean; workspace_id?: string; args?: string[]; timeout_seconds?: number; policy?: Record<string, unknown>;
  cache_project?: string; cache_mounts?: { tool: string; mode: "readonly" | "locked"; lockfile: string }[];
}
export interface Task {
  id: string; tenant: string; owner: string; node_id?: string; arch?: string; kernel_sha256?: string; template_version?: string;
  fork_parent?: string; resume_mode?: "memory" | "disk"; provisioned: boolean; deleting?: boolean; created_at: string; queued_at: string;
  placed_at?: string; ready_at?: string; first_exec_at?: string; disk_ms: number; boot_ms: number; state: string;
  spec: SandboxSpec & { readonly policy_digest?: string }; error?: string; result?: ExecResult;
}
export interface WorkspaceReport { status: string; revision: string; base_revision: string; conflicts?: string[] }
export interface ExecResult { exit_code: number; stdout?: string; stderr?: string; timed_out: boolean; truncated: boolean; execution_id?: string; error?: string; outcome_unknown?: boolean }
export interface ExecOptions { timeoutSeconds?: number; env?: string[]; workingDir?: string; signal?: AbortSignal }
export interface Page<T> { entries: T[]; next?: string }
export interface TreeEntry { name: string; kind: string }
export interface LogEntry { id: string; finished_at: string }
export interface WorkerNode { id: string; last_seen: string; arch: string; drivers: string[]; [key: string]: unknown }
export interface UsageItem { sandbox_id: string; driver: string; vcpu_seconds: number; mem_mib_seconds: number; disk_gib_hours: number }
export interface UsageResponse { tenant: string; owner: string; from: string; until: string; items: UsageItem[]; next?: string }
export interface Checkpoint { id: string; sandbox_id: string; tenant?: string; owner?: string; name?: string; parent_checkpoint?: string; generation: string; memory_sha256?: string; state_sha256?: string; root_sha256?: string; created_at: string }

const RUNNERS: Record<string, string[]> = {python: ["python3", "-c"], node: ["node", "-e"], bash: ["bash", "-lc"]};
const b64DecodeStrict = (raw: unknown): Uint8Array => {
  if (typeof raw !== "string") throw new TypeError("expected base64 string");
  const buf = Buffer.from(raw, "base64");
  if (buf.toString("base64") !== raw) throw new TypeError("invalid base64 encoding");
  return new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
};
const command = (args: string[], options: number | ExecOptions) => {
  const o = typeof options === "number" ? {timeoutSeconds: options} : options;
  return {op: "exec", args, timeout_seconds: o.timeoutSeconds ?? 0, env: o.env, working_dir: o.workingDir};
};

export class APIError extends Error {
  constructor(readonly status: number, message: string, readonly outcomeUnknown = false, readonly retryAfter: string | null = null) { super(message); }
}

export class Client {
  private readonly base: string;
  private readonly transport: typeof fetch;

  constructor(url: string, public readonly token: string = "", transport?: typeof fetch, private readonly timeoutMs = 660_000) {
    if (!Number.isSafeInteger(timeoutMs) || timeoutMs <= 0) throw new RangeError("timeoutMs must be positive");
    const address = new URL(url);
    if (address.protocol === "local:" || address.protocol === "unix:") {
      this.base = "http://localhost/v1";
      this.transport = transport ?? createUnixFetch(address.protocol === "unix:" && address.pathname ? address.pathname : defaultLocalSocketPath());
      return;
    }
    const isLoopbackHTTP = address.protocol === "http:" && (address.hostname === "127.0.0.1" || address.hostname === "localhost" || address.hostname === "[::1]");
    if ((!isLoopbackHTTP && address.protocol !== "https:") || address.username || address.password || address.search || address.hash) {
      throw new TypeError("controller URL must be HTTPS, loopback HTTP, or local:///unix://");
    }
    this.base = url.replace(/\/+$/, "") + "/v1";
    this.transport = transport ?? fetch;
  }

  static local(opts?: { socketPath?: string; transport?: typeof fetch; timeoutMs?: number }) {
    return new Client(opts?.socketPath ? "unix://" + opts.socketPath : "local://", "", opts?.transport, opts?.timeoutMs);
  }
  private id(v: string) { if (!/^[0-9a-f]{24}$/.test(v)) throw new TypeError("invalid sandbox ID"); return v; }
  private task(id: string) { return "/sandboxes/" + this.id(id); }
  private processPath(id: string, pid: string) { return this.task(id) + "/processes/" + this.id(pid); }

  private async send(method: string, path: string, body?: unknown, key?: string, signal?: AbortSignal, accept = "application/json") {
    const headers = new Headers({ Accept: accept });
    if (this.token) headers.set("Authorization", "Bearer " + this.token);
    if (key) headers.set("Idempotency-Key", key);
    if (body !== undefined) headers.set("Content-Type", "application/json");
    const deadline = AbortSignal.timeout(this.timeoutMs);
    const response = await this.transport(this.base + path, {
      method, headers, body: JSON.stringify(body), redirect: "error", signal: signal ? AbortSignal.any([signal, deadline]) : deadline,
    });
    if (!response.ok) {
      const problem = await response.json().catch(() => ({}));
      if (path.endsWith("/merge") && response.status === 409 && problem?.status === "conflict") return Response.json(problem);
      throw new APIError(response.status, problem?.error || response.statusText || `HTTP ${response.status}`, Boolean(problem?.outcome_unknown), response.headers.get("Retry-After"));
    }
    return response;
  }

  private async request<T>(method: string, path: string, body?: unknown, key?: string, signal?: AbortSignal): Promise<T> {
    const resp = await this.send(method, path, body, key, signal);
    if (resp.status === 204) return undefined as T;
    const text = await resp.text();
    return (text ? JSON.parse(text) : undefined) as T;
  }
  call<T = Record<string, unknown>>(id: string, body: unknown, signal?: AbortSignal) { return this.request<T>("POST", this.task(id) + "/call", body, undefined, signal); }
  private taskPost<T>(id: string, suffix: string, body?: unknown, key?: string, signal?: AbortSignal) { return this.request<T>("POST", this.task(id) + suffix, body, key, signal); }

  create(spec: SandboxSpec, key: string = crypto.randomUUID()) { return this.request<Task>("POST", "/sandboxes", spec, key); }
  claim(template: string, workspace?: string, key: string = crypto.randomUUID()) { return this.claimWithInfo(template, workspace, key).then(r => r.task); }
  async claimWithInfo(template: string, workspace?: string, key: string = crypto.randomUUID()) {
    const response = await this.send("POST", "/sandboxclaims", { template, workspace_id: workspace }, key);
    return {task: await response.json() as Task, source: response.headers.get("X-Basalt-Claim")};
  }
  release(id: string) { return this.request<Task>("DELETE", "/sandboxclaims/" + this.id(id)); }
  get(id: string) { return this.request<Task>("GET", this.task(id)); }
  list(after?: string) { return this.request<Task[]>("GET", "/sandboxes" + (after === undefined ? "" : "?after=" + this.id(after))); }

  async wait(id: string, state = "running", timeoutMs = 120_000): Promise<Task> {
    for (const deadline = performance.now() + timeoutMs; performance.now() < deadline; ) {
      const task = await this.request<Task>("GET", this.task(id), undefined, undefined, AbortSignal.timeout(Math.max(1, Math.ceil(deadline - performance.now()))));
      if (task.state === state) return task;
      if (["completed", "failed", "deleted", "faulted"].includes(task.state)) throw new Error(task.error || "sandbox entered " + task.state);
      await new Promise(resolve => setTimeout(resolve, Math.max(0, Math.min(250, deadline - performance.now()))));
    }
    throw new Error(`sandbox ${id} did not reach ${state}`);
  }

  exec(id: string, args: string[], options: number | ExecOptions = 0) {
    return this.call<ExecResult>(id, command(args, options), typeof options === "number" ? undefined : options.signal);
  }
  runCode(id: string, code: string, opts?: { language?: "python" | "node" | "bash"; timeoutSeconds?: number }) {
    const prefix = RUNNERS[opts?.language ?? "python"];
    if (!prefix) throw new TypeError("unsupported language " + opts?.language);
    return this.exec(id, [...prefix, code], opts?.timeoutSeconds ?? 30);
  }
  async startProcess(id: string, args: string[], o: ExecOptions & {pty?: boolean; rows?: number; cols?: number} = {}) {
    try {
      return await this.taskPost<ProcessInfo>(id, "/processes", {
        args, pty: o.pty, rows: o.rows, cols: o.cols, env: o.env, working_dir: o.workingDir, timeout_seconds: o.timeoutSeconds,
      }, undefined, o.signal);
    } catch (error) {
      if (error instanceof APIError) throw error;
      throw new APIError(502, "process start outcome unknown after disconnect", true);
    }
  }
  listProcesses(id: string) { return this.request<ProcessInfo[]>("GET", this.task(id) + "/processes"); }
  signalProcess(id: string, processId: string, signal = "TERM") { return this.request<ProcessInfo>("POST", this.processPath(id, processId) + "/signal", {signal}); }
  resizePty(id: string, processId: string, rows: number, cols: number) { return this.request<ProcessInfo>("POST", this.processPath(id, processId) + "/resize", {rows, cols}); }
  async processOutput(id: string, processId: string, offset = 0) {
    return decodeProcessPage(await this.request("GET", this.processPath(id, processId) + "/output?offset=" + checkedOffset(offset)), processId, offset);
  }
  attachProcess(id: string, processId: string, offset = 0) {
    const url = new URL(this.base + this.processPath(id, processId) + "/attach"); url.protocol = "wss:";
    return connectProcess(url, processId, this.token, offset, this.timeoutMs);
  }
  preview(id: string, port: number) {
    if (!Number.isInteger(port) || port < 1 || port > 65535) throw new RangeError("invalid preview port");
    return this.taskPost<{ url: string; cdp_http_url?: string; cdp_ws_url?: string }>(id, "/preview/" + port);
  }
  async previewUrl(id: string, port: number) {
    return (await this.preview(id, port)).url;
  }
  publishCheckpoint(checkpointId: string) {
    return this.request<Record<string, unknown>>("POST", "/checkpoints/" + this.id(checkpointId) + "/publish");
  }
  cloneCheckpoint(checkpointId: string, count: number, ttlSeconds = 300, key: string = crypto.randomUUID()) {
    return this.request<{ id: string; checkpoint_id: string; state: string; children: string[] }>(
      "POST", "/checkpoints/" + this.id(checkpointId) + "/clone", { count, ttl_seconds: ttlSeconds }, key,
    );
  }
  getRollout(batchId: string) {
    return this.request<{ id: string; checkpoint_id: string; state: string; children: string[] }>("GET", "/rollouts/" + this.id(batchId));
  }
  execRollout(batchId: string, opts: { args?: string[]; commands?: Record<string, string[]>; timeoutSeconds?: number }) {
    return this.request<Record<string, unknown>>("POST", "/rollouts/" + this.id(batchId) + "/exec", {
      args: opts.args, commands: opts.commands, timeout_seconds: opts.timeoutSeconds ?? 120,
    });
  }
  deleteRollout(batchId: string) {
    return this.request<void>("DELETE", "/rollouts/" + this.id(batchId));
  }
  fork(id: string, count = 1, key: string = crypto.randomUUID(), opts?: { fromCheckpoint?: string; mode?: "disk" | "memory" }) {
    const body: Record<string, unknown> = { count };
    if (opts?.fromCheckpoint) body.from_checkpoint = this.id(opts.fromCheckpoint);
    if (opts?.mode) body.mode = opts.mode;
    return this.taskPost<{children: string[]}>(id, "/fork", body, key);
  }
  checkpoint(id: string, name?: string) { return this.taskPost<Checkpoint>(id, "/checkpoints", name ? { name } : undefined); }
  listCheckpoints(id: string) { return this.request<Checkpoint[]>("GET", this.task(id) + "/checkpoints"); }
  rewind(id: string, checkpointId: string) { return this.taskPost<Task>(id, "/rewind", { checkpoint_id: this.id(checkpointId) }); }
  merge(child: string) { return this.taskPost<WorkspaceReport>(child, "/merge"); }
  private async workspace(id: string, op: string, revision?: string, resolve?: string[]) {
    return (await this.call<{workspace: WorkspaceReport}>(id, {op, revision, resolve})).workspace;
  }
  workspaceSave(id: string, revision?: string, resolve?: string[]) { return this.workspace(id, "workspace_save", revision, resolve); }
  workspaceSync(id: string, revision?: string, resolve?: string[]) { return this.workspace(id, "workspace_sync", revision, resolve); }

  async execStream(id: string, args: string[], onOutput: (channel: "stdout" | "stderr", bytes: Uint8Array) => void, options: number | ExecOptions = 0, signal?: AbortSignal): Promise<ExecResult> {
    if (typeof options === "object") signal = options.signal ?? signal;
    const response = await this.send("POST", this.task(id) + "/call", command(args, options), undefined, signal, "application/vnd.basalt.exec-ndjson").catch(err => {
      if (err instanceof APIError) throw err;
      throw new APIError(502, "exec outcome unknown after disconnect", true);
    });
    if (!response.body) throw new APIError(502, "exec stream missing", true);
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    let pending = "";
    try {
      for (;;) {
        const {done, value} = await reader.read().catch(() => { throw new APIError(502, "exec outcome unknown after disconnect", true); });
        if (done) throw new APIError(502, "exec outcome unknown after disconnect", true);
        pending += value;
        for (let end: number; (end = pending.indexOf("\n")) >= 0; ) {
          if (end > 12 * 1024 * 1024) throw new APIError(502, "exec record too large", true);
          let frame;
          try { frame = JSON.parse(pending.slice(0, end)); } catch { throw new APIError(502, "invalid exec frame", true); }
          if (!frame || typeof frame !== "object") throw new APIError(502, "invalid exec frame", true);
          pending = pending.slice(end + 1);
          if (frame.channel === "result" && frame.result && Number.isInteger(frame.result.exit_code)) {
            if (frame.result.error) throw new APIError(502, frame.result.error, !!frame.result.outcome_unknown);
            return frame.result as ExecResult;
          }
          if (frame.channel !== "stdout" && frame.channel !== "stderr") throw new APIError(502, "invalid exec frame", true);
          let data: Uint8Array;
          try { data = b64DecodeStrict(frame.data); } catch { throw new APIError(502, "invalid exec output frame", true); }
          onOutput(frame.channel, data);
        }
        if (pending.length > 12 * 1024 * 1024) throw new APIError(502, "exec record too large", true);
      }
    } finally { await reader.cancel().catch(() => undefined); reader.releaseLock(); }
  }

  listNodes() { return this.request<WorkerNode[]>("GET", "/nodes"); }
  private async resource<T>(id: string, op: string, fields: Record<string, string>) {
    return JSON.parse(Buffer.from((await this.call<{data: string}>(id, {op, ...fields})).data, "base64").toString("utf8")) as T;
  }
  workspaceTree(id: string, path = ".", cursor = "") { return this.resource<Page<TreeEntry>>(id, "workspace_tree", {path, cursor}); }
  executionLogs(id: string, cursor = "") { return this.resource<Page<LogEntry>>(id, "execution_logs", {cursor}); }
  executionLog(id: string, executionId: string) { return this.resource<ExecResult>(id, "execution_log", {path: this.id(executionId)}); }
  async put(id: string, path: string, bytes: Uint8Array) {
    await this.call(id, { op: "write", path, data: Buffer.from(bytes.buffer, bytes.byteOffset, bytes.byteLength).toString("base64") });
  }
  async read(id: string, path: string) {
    const buf = Buffer.from((await this.call<{ data?: string }>(id, { op: "read", path })).data || "", "base64");
    return new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  }
  install(id: string, packages: string[]) { return this.taskPost<ExecResult>(id, "/install", { packages }); }
  start(id: string) { return this.taskPost<Task>(id, "/start"); }
  pause(id: string) { return this.taskPost<Task>(id, "/pause"); }
  resume(id: string, allowDiskFallback = false) { return this.taskPost<Task>(id, "/resume", {allow_disk_fallback: allowDiskFallback}); }
  stop(id: string) { return this.taskPost<Task>(id, "/stop"); }
  remove(id: string) { return this.request<Task>("DELETE", this.task(id)); }
  usage(opts?: { from?: string; until?: string; after?: string; limit?: number; tenant?: string }) {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(opts ?? {})) if (v !== undefined) params.set(k, String(v));
    const q = params.toString();
    return this.request<UsageResponse>("GET", "/usage" + (q ? "?" + q : ""));
  }
}

export { BrowserSession } from "./browser.js";
export type { BrowserPreviewClient, CDPConnectOptions } from "./browser.js";
export { RolloutPool, cloneCheckpoint, publishCheckpoint } from "./rl.js";
export type { RolloutBatch, RolloutClient } from "./rl.js";
