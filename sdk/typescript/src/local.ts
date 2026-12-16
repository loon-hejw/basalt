import http from "node:http";
import path from "node:path";

export function defaultLocalSocketPath(): string {
  const runtimeDir = process.env.XDG_RUNTIME_DIR;
  if (runtimeDir && path.isAbsolute(runtimeDir)) {
    return path.join(runtimeDir, "basalt-local.sock");
  }
  const uid = typeof process.getuid === "function" ? process.getuid() : 0;
  return `/tmp/basalt-local-${uid}.sock`;
}

export function createUnixFetch(socketPath: string): typeof fetch {
  return (input: RequestInfo | URL, init?: RequestInit) =>
    new Promise<Response>((resolve, reject) => {
      const target = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      const headers: Record<string, string> = {};
      if (init?.headers) {
        new Headers(init.headers).forEach((v, k) => {
          headers[k] = v;
        });
      }
      const req = http.request(
        {
          socketPath,
          path: target.pathname + target.search,
          method: init?.method || "GET",
          headers,
        },
        res => {
          const chunks: Buffer[] = [];
          res.on("data", chunk => chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)));
          res.on("end", () => {
            const respHeaders = new Headers();
            for (const [k, v] of Object.entries(res.headers)) {
              if (Array.isArray(v)) respHeaders.set(k, v.join(", "));
              else if (v !== undefined) respHeaders.set(k, v);
            }
            resolve(new Response(Buffer.concat(chunks), { status: res.statusCode || 500, headers: respHeaders }));
          });
        },
      );
      req.on("error", reject);
      if (init?.signal) {
        if (init.signal.aborted) {
          req.destroy(init.signal.reason as Error);
          return;
        }
        init.signal.addEventListener("abort", () => req.destroy(init.signal?.reason as Error), { once: true });
      }
      if (typeof init?.body === "string" || init?.body instanceof Uint8Array) {
        req.write(init.body);
      }
      req.end();
    });
}
