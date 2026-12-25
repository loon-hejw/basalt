"""Experimental Desktop (Linux/Windows) and Mobile (Android) GUI automation helpers."""
from __future__ import annotations
import base64, json
from dataclasses import dataclass
from typing import Any, Dict, List, Optional


@dataclass
class DesktopClient:
    """Unified Computer-Use helper for Linux Desktop and Windows desktopvm sandboxes."""
    client: Any
    sandbox_id: str

    def _call_gui(self, op: str, payload: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        req: Dict[str, Any] = {"op": op}
        if payload is not None: req["data"] = base64.b64encode(json.dumps(payload).encode("utf-8")).decode("ascii")
        return self.client.call(self.sandbox_id, req)
    def screenshot(self, fmt: str = "png", quality: int = 85, scale: float = 1.0) -> Dict[str, Any]: return self._call_gui("gui_screenshot", {"format": fmt, "quality": quality, "scale": scale})
    def click(self, x: int, y: int, button: str = "left") -> Dict[str, Any]: return self._call_gui("gui_pointer", {"action": "right_click" if button == "right" else "click", "x": x, "y": y, "button": button})
    def drag(self, x: int, y: int, to_x: int, to_y: int) -> Dict[str, Any]: return self._call_gui("gui_pointer", {"action": "drag", "x": x, "y": y, "to_x": to_x, "to_y": to_y})
    def type_text(self, text: str) -> Dict[str, Any]: return self._call_gui("gui_keyboard", {"action": "type_text", "text": text})
    def hotkey(self, keys: List[str]) -> Dict[str, Any]: return self._call_gui("gui_keyboard", {"action": "hotkey", "keys": keys})
    def ui_tree(self, max_depth: int = 16) -> Dict[str, Any]: return self._call_gui("gui_ui_tree", {"max_depth": max_depth})


@dataclass
class MobileClient(DesktopClient):
    """Mobile-Use helper for Android sandboxes (touch, APK lifecycle, virtual sensors)."""
    def tap(self, x: int, y: int) -> Dict[str, Any]: return self._call_gui("gui_touch", {"action": "tap", "x": x, "y": y})
    def swipe(self, x: int, y: int, to_x: int, to_y: int, duration_ms: int = 300) -> Dict[str, Any]: return self._call_gui("gui_touch", {"action": "swipe", "x": x, "y": y, "to_x": to_x, "to_y": to_y, "duration_ms": duration_ms})
    def install_apk(self, apk_path: str) -> Dict[str, Any]: return self._call_gui("mobile_app", {"action": "install", "apk_path": apk_path})
    def launch_app(self, package: str) -> Dict[str, Any]: return self._call_gui("mobile_app", {"action": "launch", "package": package})
    def set_gps(self, latitude: float, longitude: float, altitude: float = 0.0) -> Dict[str, Any]: return self._call_gui("mobile_sensor", {"sensor": "gps", "latitude": latitude, "longitude": longitude, "altitude": altitude})
