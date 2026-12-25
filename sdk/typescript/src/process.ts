import { once } from "node:events";
import WebSocket, { createWebSocketStream } from "ws";

export interface ProcessInfo {
  process_id: string; state: "running" | "exited"; pty: boolean;
  exit_code?: number; signal?: string; error?: string;
}

export interface ProcessPage extends ProcessInfo {
  earliest: number; next: number; end: number; truncated: boolean;
  frames: {channel: "stdout" | "stderr" | "pty"; offset: number; data: Uint8Array}[];
}

export interface ProcessAttachment {
  readonly offset: number;
  read(): Promise<ProcessPage>;
  write(data: Uint8Array, eof?: boolean): Promise<void>;
  close(): void;
  reconnect(): Promise<ProcessAttachment>;
}

export function checkedOffset(value: number) {
  if (!Number.isSafeInteger(value) || value < 0) throw new TypeError("expected a nonnegative byte offset");
  return value;
}

export function decodeProcessPage(page: any, id: string, offset: number): ProcessPage {
  if (typeof page?.error === "string" && !page.process_id) throw new Error(page.error);
  if (page?.process_id !== id || !["running", "exited"].includes(page.state) ||
      !Number.isSafeInteger(page.next) || !Number.isSafeInteger(page.end) || page.next < offset || page.next > page.end) {
    throw new TypeError("invalid process output");
  }
  if (!Number.isSafeInteger(page.earliest) || page.earliest < 0 || page.earliest > page.end) {
    throw new TypeError("invalid process replay window");
  }
  let expected = Math.max(offset, page.earliest);
  const frames = (page.frames ?? []).map((f: {channel: string; offset: number; data: string}) => {
    if (!f || f.offset !== expected || !["stdout", "stderr", "pty"].includes(f.channel) || typeof f.data !== "string") {
      throw new TypeError("invalid process output frame");
    }
    const bytes = Buffer.from(f.data, "base64");
    if (bytes.toString("base64") !== f.data) throw new TypeError("invalid base64 process output");
    expected += bytes.length;
    return {...f, data: bytes};
  });
  if (expected !== page.next) throw new TypeError("incomplete process output page");
  return {...page, frames};
}

export async function connectProcess(url: URL, id: string, token: string, offset: number, timeout: number): Promise<ProcessAttachment> {
  const address = new URL(url);
  address.searchParams.set("offset", String(checkedOffset(offset)));
  const socket = new WebSocket(address, {
    headers: {Authorization: "Bearer " + token},
    followRedirects: false, handshakeTimeout: timeout, maxPayload: 256 << 10, perMessageDeflate: false,
  });
  const stream = createWebSocketStream(socket, {objectMode: true});
  stream.on("error", () => {});
  const frames = stream[Symbol.asyncIterator]();
  await once(socket, "open");
  return {
    get offset() { return offset; },
    async read() {
      const {value, done} = await frames.next();
      if (done) throw new Error("process attachment closed");
      const page = decodeProcessPage(JSON.parse(value.toString()), id, offset);
      offset = page.next;
      return page;
    },
    async write(data, eof = false) {
      if (data.byteLength > 65536) throw new RangeError("process input frame exceeds 64 KiB");
      const message = JSON.stringify({data: Buffer.from(data).toString("base64"), eof});
      await new Promise<void>((resolve, reject) => socket.send(message, err => err ? reject(err) : resolve()));
    },
    close() { socket.close(); },
    reconnect() { socket.close(); return connectProcess(url, id, token, offset, timeout); },
  };
}
