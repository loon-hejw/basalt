"""Batch RL Rollout helpers for veRL / OpenRLHF / AgentScope integration."""
from __future__ import annotations
import uuid
from dataclasses import dataclass, field
from typing import Any, Dict, List, Optional, Sequence


@dataclass
class RolloutPool:
    """Manages a cross-node batch of sandboxes cloned from a single published checkpoint."""
    client: Any
    batch_id: str
    checkpoint_id: str
    children: List[str] = field(default_factory=list)
    _destroyed: bool = False

    def __enter__(self) -> "RolloutPool": return self
    def __exit__(self, *_: Any) -> None: self.destroy()
    def status(self) -> Dict[str, Any]:
        return self.client._request("GET", f"/rollouts/{self.client._id(self.batch_id)}")
    def exec_batch(self, args: Optional[Sequence[str]] = None, commands: Optional[Dict[str, Sequence[str]]] = None, timeout_seconds: int = 120) -> Dict[str, Any]:
        payload: Dict[str, Any] = {"timeout_seconds": timeout_seconds}
        if args is not None: payload["args"] = list(args)
        if commands is not None: payload["commands"] = {k: list(v) for k, v in commands.items()}
        return self.client._request("POST", f"/rollouts/{self.client._id(self.batch_id)}/exec", payload)
    def destroy(self) -> None:
        if not self._destroyed:
            self._destroyed = True
            self.client._request("DELETE", f"/rollouts/{self.client._id(self.batch_id)}")


def publish_checkpoint(client: Any, checkpoint_id: str) -> Dict[str, Any]:
    return client._request("POST", f"/checkpoints/{client._id(checkpoint_id)}/publish")


def clone_checkpoint(client: Any, checkpoint_id: str, count: int, ttl_seconds: int = 300, idempotency_key: Optional[str] = None) -> RolloutPool:
    res = client._request(
        "POST",
        f"/checkpoints/{client._id(checkpoint_id)}/clone",
        {"count": count, "ttl_seconds": ttl_seconds},
        idempotency_key or uuid.uuid4().hex,
    )
    return RolloutPool(client=client, batch_id=res["id"], checkpoint_id=checkpoint_id, children=list(res.get("children") or []))
