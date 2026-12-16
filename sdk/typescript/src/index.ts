import {checkedOffset, connectProcess, decodeProcessPage} from "./process.js";
import type {ProcessInfo} from "./process.js";
import {createUnixFetch, defaultLocalSocketPath} from "./local.js";
export type {ProcessAttachment, ProcessInfo, ProcessPage} from "./process.js";

export interface SandboxSpec {
  kind?: "session" | "job" | "stage";
  driver?: "container" | "microvm" | "native";
  image?: string;
  storage?: string;
  arch?: string;
  working_dir?: string;
  network?: "none" | "egress";
  writable_root?: boolean;
  allow_package_install?: boolean;
  cpus?: number;
  memory_mib?: number;
  disk_gib?: number;
  hard_disk_quota?: boolean;
  workspace_id?: string;
  args?: string[];
  timeout_seconds?: number;
  policy?: Record<string, unknown>;
  cache_project?: string;
  cache_mounts?: { tool: string; mode: "readonly" | "locked"; lockfile: string }[];
}

export interface Task {
  id: string;
  tenant: string;
  owner: string;
  node_id?: string;
  arch?: string;
  kernel_sha256?: string;
  template_version?: string;
  fork_parent?: string;
  resume_mode?: "memory" | "disk";
  provisioned: boolean;
  deleting?: boolean;
  created_at: string;
  queued_at: string;
  placed_at?: string;
  ready_at?: string;
  first_exec_at?: string;
  disk_ms: number;
  boot_ms: number;
  state: string;
  spec: SandboxSpec & { readonly policy_digest?: string };
  error?: string;
  result?: ExecResult;
}

export interface WorkspaceReport {
  status: string;
  revision: string;
  base_revision: string;
  conflicts?: string[];
}

export interface ExecResult {
  exit_code: number;
  stdout?: string;
  stderr?: string;
  timed_out: boolean;
  truncated: boolean;
  execution_id?: string;
  error?: string;
  outcome_unknown?: boolean;
}

export interface ExecOptions {
  timeoutSeconds?: number;
  env?: string[];
  workingDir?: string;
  signal?: AbortSignal;
}
export interface Page<T> { entries: T[]; next?: string }
export interface TreeEntry { name: string; kind: string }
export interface LogEntry { id: string; finished_at: string }
export interface WorkerNode { id: string; last_seen: string; arch: string; drivers: string[]; [key: string]: unknown }

function command(args: string[], options: number | ExecOptions) {
  const o = typeof options === "number" ? {timeoutSeconds: options} : options;
  return {op: "exec", args, timeout_seconds: o.timeoutSeconds ?? 0, env: o.env, working_dir: o.workingDir};
}

export class APIError extends Error {
  constructor(readonly status: number, message: string, readonly outcomeUnknown = false, readonly retryAfter: string | null = null) {
    super(message);
  }
}

export class Client {
  private readonly base: string;
  private readonly transport: typeof fetch;

  constructor(url: string, private readonly token: string = "", transport?: typeof fetch, private readonly timeoutMs = 660_000) {
    if (!Number.isSafeInteger(timeoutMs) || timeoutMs <= 0) throw new RangeError("timeoutMs must be positive");
    const address = new URL(url);
    if (address.protocol === "local:" || address.protocol === "unix:") {
      const sock = address.protocol === "unix:" && address.pathname ? address.pathname : defaultLocalSocketPath();
      this.base = "http://localhost/v1";
      this.transport = transport ?? createUnixFetch(sock);
      return;
    }
    if (address.protocol !== "https:" || address.username || address.password || address.search || address.hash) {
      throw new TypeError("controller URL must be HTTPS or local:///unix://");
    }
    this.base = url.replace(/\/+$/, "") + "/v1";
    this.transport = transport ?? fetch;
  }

  static local(opts?: { socketPath?: string; transport?: typeof fetch; timeoutMs?: number }) {
    const url = opts?.socketPath ? "unix://" + opts.socketPath : "local://";
    return new Client(url, "", opts?.transport, opts?.timeoutMs);
  }

  private id(value: string) {
    if (!/^[0-9a-f]{24}$/.test(value)) throw new TypeError("invalid sandbox ID");
    return value;
  }

  private task(id: string) { return "/sandboxes/" + this.id(id); }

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
      if (path.endsWith("/merge") && response.status === 409 && problem?.status === "conflict") {
        return Response.json(problem);
      }
      throw new APIError(response.status, problem?.error || response.statusText || `HTTP ${response.status}`, Boolean(problem?.outcome_unknown), response.headers.get("Retry-After"));
    }
    return response;
  }

  private async request<T>(method: string, path: string, body?: unknown, key?: string, signal?: AbortSignal): Promise<T> {
    const response = await this.send(method, path, body, key, signal);
    return response.json() as Promise<T>;
  }

  create(spec: SandboxSpec, key: string = crypto.randomUUID()) {
    return this.request<Task>("POST", "/sandboxes", spec, key);
  }

  claim(template: string, workspace?: string, key: string = crypto.randomUUID()) {
    return this.claimWithInfo(template, workspace, key).then(result => result.task);
  }

  async claimWithInfo(template: string, workspace?: string, key: string = crypto.randomUUID()) {
    const response = await this.send("POST", "/sandboxclaims", { template, workspace_id: workspace }, key);
    return {task: await response.json() as Task, source: response.headers.get("X-Basalt-Claim")};
  }

  release(id: string) { return this.request<Task>("DELETE", "/sandboxclaims/" + this.id(id)); }

  get(id: string) {
    return this.request<Task>("GET", this.task(id));
  }

  list(after?: string) {
    const cursor = after === undefined ? "" : "?after=" + this.id(after);
    return this.request<Task[]>("GET", "/sandboxes" + cursor);
  }

  async wait(id: string, state = "running", timeoutMs = 120_000): Promise<Task> {
    const deadline = performance.now() + timeoutMs;
    while (performance.now() < deadline) {
      const remaining = Math.max(1, Math.ceil(deadline - performance.now()));
      const task = await this.request<Task>("GET", this.task(id), undefined, undefined, AbortSignal.timeout(remaining));
      if (task.state === state) return task;
      if (["completed", "failed", "deleted", "faulted"].includes(task.state)) throw new Error(task.error || "sandbox entered " + task.state);
      await new Promise(resolve => setTimeout(resolve, Math.max(0, Math.min(250, deadline - performance.now()))));
    }
    throw new Error(`sandbox ${id} did not reach ${state}`);
  }

  exec(id: string, args: string[], options: number | ExecOptions = 0) {
    const signal = typeof options === "number" ? undefined : options.signal;
    return this.request<ExecResult>("POST", this.task(id) + "/call", command(args, options), undefined, signal);
  }

  runCode(id: string, code: string, opts?: { language?: "python" | "node" | "bash"; timeoutSeconds?: number }) {
    const lang = opts?.language ?? "python";
    const argv =
      lang === "python" ? ["python3", "-c", code]
      : lang === "node" ? ["node", "-e", code]
      : lang === "bash" ? ["bash", "-lc", code]
      : (() => { throw new TypeError("unsupported language " + lang); })();
    return this.exec(id, argv, opts?.timeoutSeconds ?? 30);
  }

  async startProcess(id: string, args: string[], options: ExecOptions & {pty?: boolean; rows?: number; cols?: number} = {}) {
    const path = this.task(id) + "/processes";
    try {
      return await this.request<ProcessInfo>("POST", path, {
        args, pty: options.pty, rows: options.rows, cols: options.cols, env: options.env,
        working_dir: options.workingDir, timeout_seconds: options.timeoutSeconds,
      }, undefined, options.signal);
    } catch (error) {
      if (error instanceof APIError) throw error;
      throw new APIError(502, "process start outcome unknown after disconnect", true);
    }
  }

  listProcesses(id: string) { return this.request<ProcessInfo[]>("GET", this.task(id) + "/processes"); }

  private processPath(id: string, processId: string) { return this.task(id) + "/processes/" + this.id(processId); }

  signalProcess(id: string, processId: string, signal = "TERM") {
    return this.request<ProcessInfo>("POST", this.processPath(id, processId) + "/signal", {signal});
  }

  resizePty(id: string, processId: string, rows: number, cols: number) {
    return this.request<ProcessInfo>("POST", this.processPath(id, processId) + "/resize", {rows, cols});
  }

  async processOutput(id: string, processId: string, offset = 0) {
    const page = await this.request("GET", this.processPath(id, processId) + "/output?offset=" + checkedOffset(offset));
    return decodeProcessPage(page, processId, offset);
  }

  attachProcess(id: string, processId: string, offset = 0) {
    const url = new URL(this.base + this.processPath(id, processId) + "/attach");
    url.protocol = "wss:";
    return connectProcess(url, processId, this.token, offset, this.timeoutMs);
  }

  async previewUrl(id: string, port: number) {
    if (!Number.isInteger(port) || port < 1 || port > 65535) throw new RangeError("invalid preview port");
    return (await this.request<{url: string}>("POST", this.task(id) + "/preview/" + port)).url;
  }

  fork(id: string, count = 1, key: string = crypto.randomUUID(), opts?: { fromCheckpoint?: string; mode?: "disk" | "memory" }) {
    const body: Record<string, unknown> = { count };
    if (opts?.fromCheckpoint) body.from_checkpoint = this.id(opts.fromCheckpoint);
    if (opts?.mode) body.mode = opts.mode;
    return this.request<{children: string[]}>("POST", this.task(id) + "/fork", body, key);
  }

  checkpoint(id: string, name?: string) {
    return this.request<Checkpoint>("POST", this.task(id) + "/checkpoints", name ? { name } : undefined);
  }

  listCheckpoints(id: string) {
    return this.request<Checkpoint[]>("GET", this.task(id) + "/checkpoints");
  }

  rewind(id: string, checkpointId: string) {
    return this.request<Task>("POST", this.task(id) + "/rewind", { checkpoint_id: this.id(checkpointId) });
  }

  merge(child: string) { return this.request<WorkspaceReport>("POST", this.task(child) + "/merge"); }

  async workspaceSave(id: string, revision?: string, resolve?: string[]) {
    const result = await this.request<{workspace: WorkspaceReport}>("POST", this.task(id) + "/call", {op: "workspace_save", revision, resolve});
    return result.workspace;
  }

  async workspaceSync(id: string, revision?: string, resolve?: string[]) {
    const result = await this.request<{workspace: WorkspaceReport}>("POST", this.task(id) + "/call", {op: "workspace_sync", revision, resolve});
    return result.workspace;
  }

  async execStream(id: string, args: string[], onOutput: (channel: "stdout" | "stderr", bytes: Uint8Array) => void, options: number | ExecOptions = 0, signal?: AbortSignal): Promise<ExecResult> {
    if (typeof options === "object") signal = options.signal ?? signal;
    const response = await this.send("POST", this.task(id) + "/call", command(args, options), undefined,
      signal, "application/vnd.basalt.exec-ndjson").catch(err => {
        if (err instanceof APIError) throw err;
        throw new APIError(502, "exec outcome unknown after disconnect", true);
      });
    if (!response.body) throw new APIError(502, "exec stream missing", true);
    const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    let pending = "";
    try {
      for (;;) {
        const {done, value} = await reader.read().catch(() => {
          throw new APIError(502, "exec outcome unknown after disconnect", true);
        });
        if (done) throw new APIError(502, "exec outcome unknown after disconnect", true);
        pending += value;
        let end: number;
        while ((end = pending.indexOf("\n")) >= 0) {
          if (end > 12 * 1024 * 1024) throw new APIError(502, "exec record too large", true);
          let frame;
          try {
            frame = JSON.parse(pending.slice(0, end));
          } catch {
            throw new APIError(502, "invalid exec frame", true);
          }
          if (!frame || typeof frame !== "object") throw new APIError(502, "invalid exec frame", true);
          pending = pending.slice(end + 1);
          if (frame.channel === "result" && frame.result && Number.isInteger(frame.result.exit_code)) {
            if (frame.result.error) throw new APIError(502, frame.result.error, !!frame.result.outcome_unknown);
            return frame.result as ExecResult;
          }
          if (frame.channel !== "stdout" && frame.channel !== "stderr") throw new APIError(502, "invalid exec frame", true);
          let data: Uint8Array;
          try {
            if (typeof frame.data !== "string") throw new TypeError("expected base64 string");
            const decoded = atob(frame.data);
            if (btoa(decoded) !== frame.data) throw new TypeError("invalid base64 encoding");
            data = Uint8Array.from(decoded, c => c.charCodeAt(0));
          } catch {
            throw new APIError(502, "invalid exec output frame", true);
          }
          onOutput(frame.channel, data);
        }
        if (pending.length > 12 * 1024 * 1024) throw new APIError(502, "exec record too large", true);
      }
    } finally {
      await reader.cancel().catch(() => undefined);
      reader.releaseLock();
    }
  }

  listNodes() { return this.request<WorkerNode[]>("GET", "/nodes"); }

  private async resource<T>(id: string, op: string, fields: Record<string, string>) {
    const result = await this.request<{data: string}>("POST", this.task(id) + "/call", {op, ...fields});
    const bytes = Uint8Array.from(atob(result.data), c => c.charCodeAt(0));
    return JSON.parse(new TextDecoder().decode(bytes)) as T;
  }

  workspaceTree(id: string, path = ".", cursor = "") {
    return this.resource<Page<TreeEntry>>(id, "workspace_tree", {path, cursor});
  }

  executionLogs(id: string, cursor = "") {
    return this.resource<Page<LogEntry>>(id, "execution_logs", {cursor});
  }

  executionLog(id: string, executionId: string) {
    return this.resource<ExecResult>(id, "execution_log", {path: this.id(executionId)});
  }

  async put(id: string, path: string, bytes: Uint8Array) {
    const chunks: string[] = [];
    for (let i = 0; i < bytes.length; i += 16384) chunks.push(String.fromCharCode(...bytes.subarray(i, i + 16384)));
    await this.request("POST", this.task(id) + "/call", { op: "write", path, data: btoa(chunks.join("")) });
  }

  async read(id: string, path: string) {
    const result = await this.request<{ data?: string }>("POST", this.task(id) + "/call", { op: "read", path });
    return Uint8Array.from(atob(result.data || ""), char => char.charCodeAt(0));
  }

  install(id: string, packages: string[]) {
    return this.request<ExecResult>("POST", this.task(id) + "/install", { packages });
  }

  start(id: string) { return this.request<Task>("POST", this.task(id) + "/start"); }
  pause(id: string) { return this.request<Task>("POST", this.task(id) + "/pause"); }
  resume(id: string, allowDiskFallback = false) {
    return this.request<Task>("POST", this.task(id) + "/resume", {allow_disk_fallback: allowDiskFallback});
  }
  stop(id: string) { return this.request<Task>("POST", this.task(id) + "/stop"); }
  remove(id: string) { return this.request<Task>("DELETE", this.task(id)); }
  usage(opts?: { from?: string; until?: string; after?: string; limit?: number; tenant?: string }) {
    const params = new URLSearchParams();
    if (opts?.from) params.set("from", opts.from);
    if (opts?.until) params.set("until", opts.until);
    if (opts?.after) params.set("after", opts.after);
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.tenant) params.set("tenant", opts.tenant);
    const q = params.toString();
    return this.request<UsageResponse>("GET", "/usage" + (q ? "?" + q : ""));
  }
}

export interface UsageItem {
  sandbox_id: string;
  driver: string;
  vcpu_seconds: number;
  mem_mib_seconds: number;
  disk_gib_hours: number;
}

export interface UsageResponse {
  tenant: string;
  owner: string;
  from: string;
  until: string;
  items: UsageItem[];
  next?: string;
}

export interface Checkpoint {
  id: string;
  sandbox_id: string;
  tenant?: string;
  owner?: string;
  name?: string;
  parent_checkpoint?: string;
  generation: string;
  memory_sha256?: string;
  state_sha256?: string;
  root_sha256?: string;
  created_at: string;
}
