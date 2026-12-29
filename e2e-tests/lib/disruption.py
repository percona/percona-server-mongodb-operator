"""Voluntary disruptions: cordoned nodes, the Eviction API and PodDisruptionBudgets."""

import json
import logging
import subprocess
from collections.abc import Generator
from contextlib import contextmanager
from typing import Any

from .kubectl import kubectl_bin

logger = logging.getLogger(__name__)


@contextmanager
def cordoned_nodes() -> Generator[None]:
    """Cordon every node, so an evicted pod stays down. Uncordons them also on failure.

    Nodes that were cordoned before are left alone. A test that uses this needs
    `ownCluster: true` in tests.yaml: no other test can start a pod in the meantime.
    """
    nodes = json.loads(kubectl_bin("get", "nodes", "-o", "json"))["items"]
    names = [n["metadata"]["name"] for n in nodes if not n["spec"].get("unschedulable")]
    assert names, "every node is cordoned already"

    try:
        for name in names:
            kubectl_bin("cordon", name)
        logger.info(f"Cordoned {len(names)} nodes")
        yield
    finally:
        # Try every node before failing, so one error does not leave the others cordoned.
        failed = []
        for name in names:
            try:
                kubectl_bin("uncordon", name)
            except subprocess.CalledProcessError as e:
                failed.append(f"{name}: {e.stderr}")
        logger.info(f"Uncordoned {len(names) - len(failed)} of {len(names)} nodes")
        if failed:
            raise RuntimeError(f"nodes left cordoned: {failed}")


def evict_pod(pod: str, namespace: str) -> str:
    """Evict a pod. Returns "" when it was evicted, or the message when a budget refused it.

    Calls kubectl directly: kubectl_bin retries TooManyRequests as a transient error, and here
    it is the answer.
    """
    eviction = {
        "apiVersion": "policy/v1",
        "kind": "Eviction",
        "metadata": {"name": pod, "namespace": namespace},
    }
    path = f"/api/v1/namespaces/{namespace}/pods/{pod}/eviction"
    result = subprocess.run(
        ["kubectl", "create", "--raw", path, "-f", "-"],
        input=json.dumps(eviction),
        capture_output=True,
        text=True,
        check=False,
    )
    if result.returncode == 0:
        logger.info(f"{pod} was evicted")
        return ""

    message = result.stderr.strip()
    if "disruption budget" not in message:
        raise RuntimeError(f"evicting {pod} failed: {message}")
    logger.info(f"evicting {pod} was refused: {message}")
    return message


def pdb_status(name: str) -> dict[str, Any]:
    """Status of a PodDisruptionBudget, {} until the controller has seen its current spec."""
    pdb = json.loads(kubectl_bin("get", "pdb", name, "-o", "json"))
    status: dict[str, Any] = pdb.get("status", {})
    if status.get("observedGeneration") != pdb["metadata"]["generation"]:
        return {}
    return status
