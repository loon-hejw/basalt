# Browser-Use Template (CDP over Authenticated Preview)

Headless Chromium template for browser-use AI agents:

- CDP listens strictly on `127.0.0.1:9222` inside the sandbox and is exposed only through `basalt`'s tenant-authenticated `Preview URL` gateway (`POST /v1/sandboxes/{id}/preview/9222`).
- All browser outbound traffic traverses the host `egress` proxy under `Policy.allow_domains` and zero-plaintext credential injection.
