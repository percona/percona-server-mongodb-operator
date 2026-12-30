"""Helpers shared by the journal-pvc tests: the WiredTiger journal on its own PVC."""

import json
import logging
import os
from typing import Any

import pytest

from lib.kubectl import kubectl_bin
from lib.mongo import MongoManager
from lib.operator import get_operator_pod
from lib.utils import retry

logger = logging.getLogger(__name__)

CLUSTER = "some-name"
RS = "rs0"
JOURNAL_DIR = "/data/db/journal"
DATA_DIR = "/data/db"
JOURNAL_CLAIM = "mongod-journal"
DATA_CLAIM = "mongod-data"
JOURNAL_FILLER = f"{JOURNAL_DIR}/e2e-autoscaling-filler"
SNAPSHOT_CLASS_FILES = {
    "aks": "volume-snapshot-class-aks.yaml",
    "eks": "volume-snapshot-class-ebs.yaml",
    "openshift": "volume-snapshot-class-ebs.yaml",
    "gke": "volume-snapshot-class-gke.yaml",
}


def pods() -> list[str]:
    return [f"{CLUSTER}-{RS}-{i}" for i in range(3)]


def journal_pvcs() -> list[str]:
    return [f"{JOURNAL_CLAIM}-{pod}" for pod in pods()]


def data_pvcs() -> list[str]:
    return [f"{DATA_CLAIM}-{pod}" for pod in pods()]


def pvc_exists(pvc: str) -> bool:
    return (
        kubectl_bin("get", "pvc", pvc, "--ignore-not-found", "-o", "name", check=False).strip()
        != ""
    )


def pvc_field(pvc: str, jsonpath: str) -> str:
    return kubectl_bin("get", "pvc", pvc, "-o", f"jsonpath={jsonpath}").strip()


def pvc_capacity(pvc: str) -> str:
    return pvc_field(pvc, "{.status.capacity.storage}")


def pvc_request(pvc: str) -> str:
    return pvc_field(pvc, "{.spec.resources.requests.storage}")


def sts_claims() -> dict[str, str]:
    raw = kubectl_bin(
        "get",
        "sts",
        f"{CLUSTER}-{RS}",
        "-o",
        "jsonpath={range .spec.volumeClaimTemplates[*]}{.metadata.name}={.spec.resources.requests.storage}{'\\n'}{end}",
    ).strip()
    return dict(line.split("=", 1) for line in raw.splitlines())


def mount_device(pod: str, path: str) -> str:
    output = kubectl_bin("exec", pod, "-c", "mongod", "--", "df", "-P", path).strip()
    return output.splitlines()[-1].split()[0]


def container_mounts(pod: str, container: str) -> dict[str, str]:
    spec = json.loads(kubectl_bin("get", "pod", pod, "-o", "json"))["spec"]
    target = next(c for c in spec["containers"] if c["name"] == container)
    return {m["name"]: m["mountPath"] for m in target["volumeMounts"]}


def journal_files(pod: str) -> list[str]:
    output = kubectl_bin(
        "exec", pod, "-c", "mongod", "--", "sh", "-c", f"ls {JOURNAL_DIR}"
    ).strip()
    return output.split()


def journal_df_kb(pod: str) -> tuple[int, int]:
    output = kubectl_bin("exec", pod, "-c", "mongod", "--", "df", "-P", "-k", JOURNAL_DIR).strip()
    fields = output.splitlines()[-1].split()
    return int(fields[1]), int(fields[2])


def journal_used_bytes(pod: str) -> int:
    _, used_kb = journal_df_kb(pod)
    return used_kb * 1024


def fill_journal(pod: str, target_percent: int) -> None:
    total_kb, used_kb = journal_df_kb(pod)
    fill_mb = (total_kb * target_percent // 100 - used_kb) // 1024
    if fill_mb <= 0:
        return
    logger.info(
        f"Filling {JOURNAL_DIR} on {pod} with {fill_mb}MiB to cross the autoscaling threshold"
    )
    kubectl_bin(
        "exec",
        pod,
        "-c",
        "mongod",
        "--",
        "dd",
        "if=/dev/zero",
        f"of={JOURNAL_FILLER}",
        "bs=1M",
        f"count={fill_mb}",
    )


def remove_journal_filler(pod: str) -> None:
    kubectl_bin("exec", pod, "-c", "mongod", "--", "rm", "-f", JOURNAL_FILLER, check=False)


def patch_enable_journal_storage(size: str) -> None:
    kubectl_bin(
        "patch",
        "psmdb",
        CLUSTER,
        "--type=json",
        "-p",
        json.dumps(
            [
                {
                    "op": "add",
                    "path": "/spec/replsets/0/journalStorage",
                    "value": {
                        "persistentVolumeClaim": {
                            "accessModes": ["ReadWriteOnce"],
                            "resources": {"requests": {"storage": size}},
                        }
                    },
                }
            ]
        ),
    )


def wait_sts_claims(expected: list[str], max_attempts: int = 60, delay: int = 5) -> None:
    logger.info(f"Waiting for statefulset volume claim templates {expected}")
    try:
        retry(
            lambda: sorted(sts_claims()),
            max_attempts=max_attempts,
            delay=delay,
            condition=lambda claims: claims == sorted(expected),
        )
    except RuntimeError:
        pytest.fail(f"Statefulset claim templates are {sts_claims()}, expected {expected}")


def _journal_storage_specs() -> dict[str, dict[str, Any]]:
    """Every journalStorage of the mongod members by JSON patch path, the one in effect first.

    An instance inherits journalStorage from its replset until autoscaling grows it: the
    operator then writes the new size on the instance, and that value wins.
    """
    replset = json.loads(kubectl_bin("get", "psmdb", CLUSTER, "-o", "json"))["spec"]["replsets"][0]
    owners = {
        f"/spec/replsets/0/instances/{i}": instance
        for i, instance in enumerate(replset.get("instances") or [])
        if instance["name"] == "mongod"
    }
    owners["/spec/replsets/0"] = replset
    return {
        f"{path}/journalStorage": owner["journalStorage"]
        for path, owner in owners.items()
        if owner.get("journalStorage")
    }


def journal_storage_request() -> str:
    """Journal size the mongod members use, '' when journalStorage is not set."""
    for spec in _journal_storage_specs().values():
        return str(spec["persistentVolumeClaim"]["resources"]["requests"]["storage"])
    return ""


def patch_journal_storage(size: str) -> None:
    kubectl_bin(
        "patch",
        "psmdb",
        CLUSTER,
        "--type=json",
        "-p",
        json.dumps(
            [
                {
                    "op": "replace",
                    "path": "/spec/replsets/0/journalStorage/persistentVolumeClaim/resources/requests/storage",
                    "value": size,
                }
            ]
        ),
    )


def remove_journal_storage() -> None:
    kubectl_bin(
        "patch",
        "psmdb",
        CLUSTER,
        "--type=json",
        "-p",
        json.dumps([{"op": "remove", "path": path} for path in _journal_storage_specs()]),
    )


def patch_autoscaling(threshold: int, growth_step: str, max_size: str) -> None:
    kubectl_bin(
        "patch",
        "psmdb",
        CLUSTER,
        "--type=merge",
        "-p",
        json.dumps(
            {
                "spec": {
                    "storageScaling": {
                        "enableVolumeScaling": True,
                        "autoscaling": {
                            "enabled": True,
                            "triggerThresholdPercent": threshold,
                            "growthStep": growth_step,
                            "maxSize": max_size,
                        },
                    }
                }
            }
        ),
    )


def operator_logs() -> str:
    args = ["logs", get_operator_pod(), "--tail=200"]
    operator_ns = os.environ.get("OPERATOR_NS")
    if operator_ns:
        args += ["-n", operator_ns]
    return kubectl_bin(*args, check=False)


def wait_claim_size(claim: str, expected: str, max_attempts: int = 60, delay: int = 5) -> None:
    logger.info(f"Waiting for claim template {claim} to request {expected}")
    try:
        retry(
            lambda: sts_claims().get(claim),
            max_attempts=max_attempts,
            delay=delay,
            condition=lambda size: size == expected,
        )
    except RuntimeError:
        pytest.fail(
            f"Claim template {claim} requests {sts_claims().get(claim)}, expected {expected}"
        )


def wait_pvc_capacity(pvc: str, expected: str, max_attempts: int = 120, delay: int = 10) -> None:
    logger.info(f"Waiting for PVC {pvc} to reach {expected}")
    try:
        retry(
            lambda: pvc_capacity(pvc),
            max_attempts=max_attempts,
            delay=delay,
            condition=lambda size: size == expected,
        )
    except RuntimeError:
        pytest.fail(f"PVC {pvc} is {pvc_capacity(pvc)}, expected {expected}")


def default_storageclass() -> str:
    return kubectl_bin(
        "get",
        "sc",
        "-o",
        'jsonpath={.items[?(@.metadata.annotations.storageclass\\.kubernetes\\.io/is-default-class=="true")].metadata.name}',
    ).strip()


def allows_volume_expansion() -> bool:
    storageclass = default_storageclass()
    if storageclass == "":
        return False
    return (
        kubectl_bin(
            "get",
            "sc",
            storageclass,
            "-o",
            "jsonpath={.allowVolumeExpansion}",
            check=False,
        ).strip()
        == "true"
    )


def cr_state(kind: str, name: str) -> str:
    return kubectl_bin("get", kind, name, "-o", "jsonpath={.status.state}", check=False).strip()


def wait_cr_ready(kind: str, name: str, max_attempts: int = 120, delay: int = 10) -> None:
    logger.info(f"Waiting for {kind}/{name} to be ready")
    try:
        retry(
            lambda: cr_state(kind, name),
            max_attempts=max_attempts,
            delay=delay,
            condition=lambda state: state in ("ready", "error"),
        )
    except RuntimeError:
        pytest.fail(f"{kind}/{name} is {cr_state(kind, name)}, expected ready")
    state = cr_state(kind, name)
    assert state == "ready", f"{kind}/{name} ended in state {state}"


def seed_count(psmdb_client: MongoManager, namespace: str) -> str:
    uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{namespace}"
    return psmdb_client.run_mongosh(
        "db.getSiblingDB('journalStorage').seedData.countDocuments({})",
        uri,
        driver="mongodb",
    ).strip()


def member_seed_count(psmdb_client: MongoManager, namespace: str, pod: str) -> str:
    member = (
        f"mongodb://testWriter:testWriter123456@{pod}.{CLUSTER}-{RS}.{namespace}.svc.cluster.local:27017"
        "/admin?directConnection=true&readPreference=secondaryPreferred"
    )
    return psmdb_client.run_mongosh(
        f"connect('{member}').getSiblingDB('journalStorage').seedData.countDocuments({{}})",
        f"testWriter:testWriter123456@{CLUSTER}-{RS}.{namespace}",
        driver="mongodb",
    ).strip()


def pbm_running_op() -> str:
    output = kubectl_bin(
        "exec",
        pods()[0],
        "-c",
        "backup-agent",
        "--",
        "pbm",
        "status",
        "-o",
        "json",
        "-s",
        "running",
        check=False,
    )
    try:
        return str(json.loads(output).get("running", {}).get("opID"))
    except json.JSONDecodeError:
        return "unknown"


def wait_pbm_idle(max_attempts: int = 60, delay: int = 10) -> None:
    logger.info("Waiting for PBM operations to finish")
    try:
        retry(
            pbm_running_op,
            max_attempts=max_attempts,
            delay=delay,
            condition=lambda op: op == "None",
        )
    except RuntimeError:
        pytest.fail(f"PBM operation {pbm_running_op()} is still running")
