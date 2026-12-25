export interface BrowserPreviewClient {
  preview(sandboxId: string, port: number): Promise<{ url: string; cdp_http_url?: string; cdp_ws_url?: string }>;
  token?: string;
}

export interface CDPConnectOptions { endpointURL: string; headers: Record<string, string> }

export class BrowserSession {
  constructor(
    private readonly client: BrowserPreviewClient,
    public readonly sandboxId: string,
    public readonly cdpPort = 9222,
    public readonly novncPort = 6080,
  ) {}

  async cdpEndpoints() {
    const res = await this.client.preview(this.sandboxId, this.cdpPort);
    return { url: res.url, cdpHttpUrl: res.cdp_http_url ?? res.url, cdpWsUrl: res.cdp_ws_url ?? "" };
  }

  async cdpConnectOptions(token?: string): Promise<CDPConnectOptions> {
    const { cdpHttpUrl } = await this.cdpEndpoints();
    const bearer = token ?? this.client.token ?? "";
    return { endpointURL: cdpHttpUrl, headers: bearer ? { Authorization: `Bearer ${bearer}` } : {} };
  }

  async liveViewUrl() { return (await this.client.preview(this.sandboxId, this.novncPort)).url; }
}
