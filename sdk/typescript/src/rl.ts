export interface RolloutBatch {
  id: string;
  checkpoint_id: string;
  requested_count?: number;
  ready_count?: number;
  failed_count?: number;
  state: string;
  children: string[];
  ttl_seconds?: number;
}

export interface RolloutClient {
  publishCheckpoint(checkpointId: string): Promise<Record<string, unknown>>;
  cloneCheckpoint(checkpointId: string, count: number, ttlSeconds?: number, key?: string): Promise<RolloutBatch>;
  getRollout(batchId: string): Promise<RolloutBatch>;
  execRollout(batchId: string, opts: { args?: string[]; commands?: Record<string, string[]>; timeoutSeconds?: number }): Promise<Record<string, unknown>>;
  deleteRollout(batchId: string): Promise<void>;
}

export class RolloutPool {
  private destroyed = false;
  constructor(
    private readonly client: RolloutClient,
    public readonly batchId: string,
    public readonly checkpointId: string,
    public readonly children: string[] = [],
  ) {}

  status() { return this.client.getRollout(this.batchId); }
  execBatch(opts: { args?: string[]; commands?: Record<string, string[]>; timeoutSeconds?: number }) {
    return this.client.execRollout(this.batchId, opts);
  }
  async destroy() {
    if (!this.destroyed) {
      this.destroyed = true;
      await this.client.deleteRollout(this.batchId);
    }
  }
}

export function publishCheckpoint(client: RolloutClient, checkpointId: string) {
  return client.publishCheckpoint(checkpointId);
}

export async function cloneCheckpoint(client: RolloutClient, checkpointId: string, count: number, ttlSeconds = 300, key?: string) {
  const res = await client.cloneCheckpoint(checkpointId, count, ttlSeconds, key);
  return new RolloutPool(client, res.id, checkpointId, res.children ?? []);
}
