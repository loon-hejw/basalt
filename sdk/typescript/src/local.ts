import http from "node:http";
import path from "node:path";

export function defaultLocalSocketPath(): string {
  const runtimeDir = process.env.XDG_RUNTIME_DIR;
  if (runtimeDir && path.isAbsolute(runtimeDir)) return path.join(runtimeDir, "basalt-local.sock");
  return `/tmp/basalt-local-${typeof process.getuid === "function" ? process.getuid() : 0}.sock`;
}

export function createUnixFetch(socketPath: string): typeof fetch {
  return (input: RequestInfo | URL, init?: RequestInit) =>
    new Promise<Response>((resolve, reject) => {
      const target = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      const headers: Record<string, string> = {};
      if (init?.headers) new Headers(init.headers).forEach((v, k) => { headers[k] = v; });
      const req = http.request(
        { socketPath, path: target.pathname + target.search, method: init?.method || "GET", headers, signal: init?.signal ?? undefined },
        res => {
          const chunks: Buffer[] = [];
          res.on("data", chunk => chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)));
          res.on("end", () => {
            const respHeaders = new Headers();
            for (const [k, v] of Object.entries(res.headers)) {
              if (v !== undefined) respHeaders.set(k, Array.isArray(v) ? v.join(", ") : v);
            }
            resolve(new Response(Buffer.concat(chunks), { status: res.statusCode || 500, headers: respHeaders }));
          });
        },
      );
      req.on("error", reject);
      if (typeof init?.body === "string" || init?.body instanceof Uint8Array) req.write(init.body);
      req.end();
    });
}
