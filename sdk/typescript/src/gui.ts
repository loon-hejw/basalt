export interface GUICallClient {
  call(sandboxId: string, request: Record<string, unknown>): Promise<Record<string, unknown>>;
}

export class DesktopClient {
  constructor(protected readonly client: GUICallClient, public readonly sandboxId: string) {}

  protected callGUI(op: string, payload?: Record<string, unknown>) {
    const req: Record<string, unknown> = { op };
    if (payload) req.data = Buffer.from(JSON.stringify(payload), "utf8").toString("base64");
    return this.client.call(this.sandboxId, req);
  }

  screenshot(format: "png" | "webp" = "png", quality = 85, scale = 1.0) { return this.callGUI("gui_screenshot", { format, quality, scale }); }
  click(x: number, y: number, button: "left" | "right" = "left") { return this.callGUI("gui_pointer", { action: button === "right" ? "right_click" : "click", x, y, button }); }
  typeText(text: string) { return this.callGUI("gui_keyboard", { action: "type_text", text }); }
  hotkey(keys: string[]) { return this.callGUI("gui_keyboard", { action: "hotkey", keys }); }
  uiTree(maxDepth = 16) { return this.callGUI("gui_ui_tree", { max_depth: maxDepth }); }
}

export class MobileClient extends DesktopClient {
  tap(x: number, y: number) { return this.callGUI("gui_touch", { action: "tap", x, y }); }
  swipe(x: number, y: number, toX: number, toY: number, durationMs = 300) { return this.callGUI("gui_touch", { action: "swipe", x, y, to_x: toX, to_y: toY, duration_ms: durationMs }); }
  installAPK(apkPath: string) { return this.callGUI("mobile_app", { action: "install", apk_path: apkPath }); }
  launchApp(pkg: string) { return this.callGUI("mobile_app", { action: "launch", package: pkg }); }
  setGPS(latitude: number, longitude: number, altitude = 0) { return this.callGUI("mobile_sensor", { sensor: "gps", latitude, longitude, altitude }); }
}
