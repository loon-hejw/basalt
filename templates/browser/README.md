# Browser-Use Template (Headless & GUI Dual Mode over Authenticated Preview)

Chromium sandbox template for browser-use AI agents with session-level isolation:

- **Headless mode (default)**: `BROWSER_MODE=headless` runs Chromium `--headless=new` with CDP bound strictly to `127.0.0.1:9222`.
- **GUI mode (human-in-the-loop)**: `BROWSER_MODE=gui` starts `Xvfb :99`, `fluxbox`, `x11vnc`, and `websockify/noVNC` on `127.0.0.1:6080` alongside headed Chromium (CDP still on `127.0.0.1:9222`).
- **CDP Gateway**: `POST /v1/sandboxes/{id}/preview/9222` returns `url`, `cdp_http_url`, and `cdp_ws_url`; the preview gateway rewrites `/json/*` `webSocketDebuggerUrl` to `wss://<preview-host>/...` and supports Bearer token WebSocket connections for Playwright/Puppeteer.
- **Human takeover**: `POST /v1/sandboxes/{id}/preview/6080` returns the authenticated `live_view_url` for noVNC.
- **Egress isolation**: All outbound browser traffic traverses the host `egress` proxy under `Policy.allow_domains`, optional `egress_proxy_profile`, and zero-plaintext credential injection.
