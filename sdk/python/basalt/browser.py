"""High-level Browser Sandbox session helpers for Playwright / Puppeteer / noVNC."""
from __future__ import annotations
from dataclasses import dataclass
from typing import Any, Dict, Optional


@dataclass
class BrowserSession:
    """Wraps a running basalt browser sandbox with CDP and live-view helpers."""
    client: Any
    sandbox_id: str
    cdp_port: int = 9222
    novnc_port: int = 6080

    def cdp_endpoints(self) -> Dict[str, str]:
        res = self.client.preview(self.sandbox_id, self.cdp_port)
        return {k: res.get(k, "") for k in ("url", "cdp_http_url", "cdp_ws_url")}
    def cdp_url(self) -> str: ep = self.cdp_endpoints(); return ep["cdp_http_url"] or ep["url"]
    def cdp_ws_url(self) -> str: return self.cdp_endpoints()["cdp_ws_url"]
    def connect_options(self, token: Optional[str] = None) -> Dict[str, Any]:
        bearer = token or getattr(self.client, "token", "") or ""
        return {"endpoint_url": self.cdp_url(), "headers": {"Authorization": f"Bearer {bearer}"} if bearer else {}}
    def live_view_url(self) -> str: return self.client.preview(self.sandbox_id, self.novnc_port).get("url", "")
