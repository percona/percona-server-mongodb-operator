"""Helpers for PerconaServerMongoDBBackup / PerconaServerMongoDBRestore objects."""

import json
import logging
import os
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import Any

import yaml

from .allure_support import step
from .kubectl import kubectl_bin, wait_cluster_consistency
from .secrets import get_secret_data
from .utils import aws_cli_s3, retry

logger = logging.getLogger(__name__)

# Default S3 storage: the in-cluster SeaweedFS deployed by the deploy_s3_storage
# fixture, and the secret with its credentials (conf/s3-secret.yml).
S3_ENDPOINT = "http://s3-storage-all-in-one:8333"
S3_SECRET = "s3-secret"

_AGENT_READY_MARKER = "listening for the commands"


# PLATFORM -> manifest under e2e-tests/conf (mirrors deploy_volume_snapshot_class in functions)
_SNAPSHOT_CLASS_FILES = {
    "aks": "volume-snapshot-class-aks.yaml",
    "eks": "volume-snapshot-class-ebs.yaml",
    "openshift": "volume-snapshot-class-ebs.yaml",
    "gke": "volume-snapshot-class-gke.yaml",
    "rancher": "volume-snapshot-class-rancher.yaml",
}


def _setup_rancher_backup_storage(
    conf_dir: str, namespace: str, s3_fullname: str = "s3-storage"
) -> None:
    """Point Longhorn's default backup target at the in-cluster S3 fixture."""
    secret = yaml.safe_load(Path(f"{conf_dir}/s3-secret.yml").read_text())
    secret["metadata"]["name"] = "s3-secret-longhorn"
    secret.setdefault("stringData", {})["AWS_ENDPOINTS"] = (
        f"http://{s3_fullname}-all-in-one.{namespace}.svc.cluster.local:8333"
    )
    kubectl_bin("apply", "-n", "longhorn-system", "-f", "-", input_data=yaml.dump(secret))

    kubectl_bin(
        "-n",
        "longhorn-system",
        "patch",
        "backuptargets.longhorn.io",
        "default",
        "--type=merge",
        "-p",
        json.dumps(
            {
                "spec": {
                    "backupTargetURL": "s3://operator-testing@us-east-1/",
                    "credentialSecret": "s3-secret-longhorn",
                }
            }
        ),
    )


def deploy_volume_snapshot_class(conf_dir: str, namespace: str) -> None:
    """Install the VolumeSnapshotClass matching the platform under test."""
    platform = os.environ.get("PLATFORM", "")
    manifest = _SNAPSHOT_CLASS_FILES.get(platform)
    if not manifest:
        raise RuntimeError(
            f"Unsupported Kubernetes environment for volume snapshot class: {platform or 'unset'}"
        )

    if platform == "rancher":
        _setup_rancher_backup_storage(conf_dir, namespace)

    kubectl_bin("apply", "-f", f"{conf_dir}/{manifest}")


def get_volume_snapshot_class() -> str:
    """Return the name of the first VolumeSnapshotClass in the cluster."""
    name = kubectl_bin(
        "get", "volumesnapshotclass", "-o", "jsonpath={.items[0].metadata.name}", check=False
    ).strip()
    if not name:
        raise RuntimeError("No VolumeSnapshotClass found in the cluster")
    return name


def get_backup_snapshots(backup_name: str) -> list[dict[str, str]]:
    """Return .status.snapshots of a psmdb-backup, keyed by PBM's replset names."""
    raw = kubectl_bin(
        "get", "psmdb-backup", backup_name, "-o", "jsonpath={.status.snapshots}"
    ).strip()
    if not raw:
        return []
    snapshots: list[dict[str, str]] = json.loads(raw)
    return snapshots


def wait_backup_agent(pod: str, timeout: int = 1800) -> None:
    """Wait until the pbm-agent sidecar of a pod is listening for commands.

    Only data-bearing pods have the sidecar; an arbiter never gets one.
    """
    logger.info(f"Waiting for pbm-agent in {pod}")
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        logs = kubectl_bin("logs", pod, "-c", "backup-agent", check=False)
        if _AGENT_READY_MARKER in logs:
            logger.info(f"pbm-agent is ready in {pod}")
            return
        time.sleep(5)

    raise TimeoutError(f"pbm-agent in {pod} was not ready within {timeout}s")


@step("Check {file} of backup {backup_name} ({replset}) in S3 storage")
def check_backup_in_s3_storage(
    backup_name: str,
    replset: str,
    file: str = "filelist.pbm",
    timeout: int = 60,
    endpoint: str = S3_ENDPOINT,
    secret_name: str = S3_SECRET,
) -> None:
    """Assert that `file` of `backup_name` exists in the S3 storage at `endpoint`.

    By default this is the in-cluster SeaweedFS. The credentials are read from the
    AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY keys of `secret_name`.
    """
    access_key_id = get_secret_data(secret_name, "AWS_ACCESS_KEY_ID")
    secret_access_key = get_secret_data(secret_name, "AWS_SECRET_ACCESS_KEY")
    assert access_key_id and secret_access_key, (
        f"secret/{secret_name} has no AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY"
    )

    destination = kubectl_bin(
        "get", "psmdb-backup", backup_name, "-o", "jsonpath={.status.destination}"
    ).strip()
    assert destination.startswith("s3://"), (
        f"psmdb-backup/{backup_name} has no s3 destination: {destination!r}"
    )
    key = f"{destination.removesuffix('.json')}/{replset}/{file}"
    listing = retry(
        lambda: aws_cli_s3(f"s3 ls {key}", endpoint, access_key_id, secret_access_key),
        max_attempts=max(timeout // 5, 1),
        delay=5,
        condition=lambda out: file in out,
    )
    logger.info(f"{key} found in storage: {listing.strip()}")


@step("Run {backup_type} backup to {storage}")
def run_backup(
    test_dir: str,
    storage: str,
    backup_name: str = "",
    backup_type: str = "logical",
    cluster_name: str = "",
) -> str:
    """Start a backup from the test's conf/backup-<storage>.yml and return its name."""
    name = backup_name or f"backup-{storage}"
    manifest = Path(test_dir) / "conf" / f"backup-{storage}.yml"

    doc = yaml.safe_load(manifest.read_text())
    doc["metadata"]["name"] = name
    doc["spec"]["storageName"] = storage
    doc["spec"]["type"] = backup_type
    if cluster_name:
        doc["spec"]["clusterName"] = cluster_name

    logger.info(f"Running backup {name}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(doc))
    return name


def backup_field(name: str, path: str) -> str:
    """Read a jsonpath of a psmdb-backup, "" when it cannot be read."""
    return kubectl_bin(
        "get", "psmdb-backup", name, "-o", f"jsonpath={{{path}}}", check=False
    ).strip()


@step("Wait for backup {backup_name} to be {target_state}")
def wait_backup(backup_name: str, target_state: str = "ready", timeout: int = 600) -> None:
    """Wait for a psmdb-backup to reach `target_state`, failing fast on error."""
    logger.info(f"Waiting for psmdb-backup/{backup_name} to reach {target_state} state")
    deadline = time.monotonic() + timeout
    state = ""
    while time.monotonic() < deadline:
        state = backup_field(backup_name, ".status.state")
        if state == target_state:
            logger.info(f"psmdb-backup/{backup_name} is {target_state}")
            return
        if state == "error":
            error = backup_field(backup_name, ".status.error")
            raise AssertionError(f"psmdb-backup/{backup_name} is in error state: {error}")
        time.sleep(1)

    raise TimeoutError(
        f"Timeout waiting for psmdb-backup/{backup_name} to reach {target_state} state. "
        f"Last state: {state or 'unknown'}"
    )


@step("Run restore of backup {backup_name}")
def run_restore(
    test_dir: str,
    backup_name: str,
    cluster_name: str = "",
    restore_name: str = "",
    pitr_type: str = "",
    pitr_date: str = "",
) -> str:
    """Start a restore of `backup_name` from the test's conf/restore.yml and return its name.

    With `pitr_type` the restore recovers to a point in time; `pitr_date` is the
    target for type "date" (see format_pitr_date). Whether it runs logically or
    physically is not set here: the operator takes it from the backup.
    """
    name = restore_name or f"restore-{backup_name}"
    manifest = Path(test_dir) / "conf" / "restore.yml"

    doc = yaml.safe_load(manifest.read_text())
    doc["metadata"]["name"] = name
    doc["spec"]["backupName"] = backup_name
    if cluster_name:
        doc["spec"]["clusterName"] = cluster_name
    if pitr_type:
        pitr = {"type": pitr_type}
        if pitr_date:
            pitr["date"] = pitr_date
        doc["spec"]["pitr"] = pitr

    logger.info(f"Running restore {name}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(doc))
    return name


def restore_field(name: str, path: str) -> str:
    """Read a jsonpath of a psmdb-restore, "" when it cannot be read."""
    return kubectl_bin(
        "get", "psmdb-restore", name, "-o", f"jsonpath={{{path}}}", check=False
    ).strip()


@step("Wait for restore {restore_name} to be {target_state}")
def wait_restore(
    restore_name: str,
    cluster_name: str,
    target_state: str = "ready",
    wait_consistency: bool = True,
    timeout: int = 1780,
) -> None:
    """Wait for a psmdb-restore to reach `target_state`, failing fast on error.

    `restore_name` is the restore object name, not the backup it restores from.
    """
    logger.info(f"Waiting for psmdb-restore/{restore_name} to reach {target_state} state")
    deadline = time.monotonic() + timeout
    state = ""
    while time.monotonic() < deadline:
        state = restore_field(restore_name, ".status.state")
        if state == target_state:
            logger.info(f"psmdb-restore/{restore_name} is {target_state}")
            break
        if state == "error":
            error = restore_field(restore_name, ".status.error")
            raise AssertionError(f"psmdb-restore/{restore_name} is in error state: {error}")
        time.sleep(5)
    else:
        raise TimeoutError(
            f"Timeout waiting for psmdb-restore/{restore_name} to reach {target_state} state. "
            f"Last state: {state or 'unknown'}"
        )

    if wait_consistency:
        wait_cluster_consistency(cluster_name)


def pbm_status(pod: str, *extra_args: str, check: bool = True) -> str:
    """Run `pbm status -o json` in a pod's backup-agent container and return the raw output."""
    return kubectl_bin(
        "exec",
        pod,
        "-c",
        "backup-agent",
        "--",
        "pbm",
        "status",
        "-o",
        "json",
        *extra_args,
        check=check,
    )


def pbm_agent_pod(cluster_name: str, timeout: int = 300) -> str:
    """Return a pod of the cluster that runs a backup-agent container.

    Any data-bearing pod has one; arbiters, mongos and vector-search pods do not.
    Looked up by label rather than by name, so it works whatever the replica set
    topology is (instances[] has no `<cluster>-rs0-0` unless a group is named mongod).
    """
    deadline = time.monotonic() + timeout
    listing = ""
    while time.monotonic() < deadline:
        listing = kubectl_bin(
            "get",
            "pods",
            "-l",
            f"app.kubernetes.io/instance={cluster_name}",
            "-o",
            'jsonpath={range .items[*]}{.metadata.name}{" "}{.spec.containers[*].name}{"\\n"}{end}',
            check=False,
        )
        for line in listing.splitlines():
            pod, *containers = line.split()
            if "backup-agent" in containers:
                return pod
        time.sleep(5)

    raise TimeoutError(
        f"No pod of {cluster_name} runs a backup-agent container after {timeout}s. "
        f"Last listing: {listing.strip() or 'empty'}"
    )


@step("Wait for PBM operations on {cluster_name} to finish")
def wait_for_pbm_operations(cluster_name: str, timeout: int = 2700) -> None:
    """Wait until no PBM operation is running on the cluster."""
    pod = pbm_agent_pod(cluster_name)
    logger.info(f"Waiting for PBM operations on {cluster_name} to finish (via {pod})")
    deadline = time.monotonic() + timeout
    running: dict[str, Any] = {}
    while time.monotonic() < deadline:
        out = pbm_status(pod, "-s", "running", check=False)
        try:
            running = json.loads(out).get("running") or {}
        except json.JSONDecodeError:
            running = {"opID": "unknown"}
        if running.get("opID") is None:
            logger.info(f"No PBM operation is running on {cluster_name}")
            return
        time.sleep(5)

    raise TimeoutError(
        f"Timeout waiting for PBM operations on {cluster_name} to finish. Last running: {running}"
    )


def latest_oplog_chunk_ts(pod: str) -> int:
    """End of the newest uploaded PITR oplog chunk, as a unix timestamp.

    0 when PITR has not produced a chunk yet, so callers can poll on it without
    special-casing the empty state.
    """
    status: dict[str, Any] = json.loads(pbm_status(pod))
    chunks = ((status.get("backups") or {}).get("pitrChunks") or {}).get("pitrChunks") or []
    if not chunks:
        return 0
    return int(((chunks[-1].get("range") or {}).get("end")) or 0)


@step("Wait for oplog chunks in {pod} to pass {target_ts}")
def wait_for_oplog_past(pod: str, target_ts: int, timeout: int = 900) -> None:
    """Wait until an uploaded oplog chunk covers target_ts.

    A PITR restore to a target the chunks do not reach yet is rejected by the
    operator (GetPITRChunkContains), so every date restore has to wait here
    first rather than assume the agent has caught up.
    """
    target = format_pitr_date(target_ts)
    deadline = time.monotonic() + timeout
    latest = 0
    while time.monotonic() < deadline:
        latest = latest_oplog_chunk_ts(pod)
        logger.info(f"latest oplog chunk {format_pitr_date(latest)} vs target {target}")
        if latest > target_ts:
            return
        time.sleep(5)

    raise TimeoutError(
        f"Timeout after {timeout}s waiting for oplog chunks to cover {target}. "
        f"Last chunk ends at {format_pitr_date(latest)}"
    )


def format_pitr_date(ts: float) -> str:
    """Format a unix timestamp the way spec.pitr.date is parsed ("2006-01-02 15:04:05" UTC)."""
    return datetime.fromtimestamp(int(ts), tz=UTC).strftime("%Y-%m-%d %H:%M:%S")


def now_ts() -> int:
    return int(time.time())


def _psmdb(cluster_name: str) -> tuple[str, set[str], str]:
    """(state, resync annotations present, kubectl stderr); state is "" on a failed read."""

    RESYNC_ANNOTATIONS = {"percona.com/resync-pbm", "percona.com/resync-in-progress"}

    out = kubectl_bin("get", "psmdb", cluster_name, "-o", "json", check=False, return_stderr=True)
    try:
        cr = json.loads(out)
    except json.JSONDecodeError:
        return "", set(), out.strip()
    annotations = cr["metadata"].get("annotations") or {}
    return str(cr.get("status", {}).get("state", "")), RESYNC_ANNOTATIONS & set(annotations), ""


@step("Wait for physical restore {restore_name} on {cluster_name}")
def wait_physical_restore(
    restore_name: str,
    cluster_name: str,
    timeout: int = 1800,
    error_grace: int = 600,
    resync_timeout: int = 600,
) -> None:
    """Wait for a physical restore and for the cluster rebuild it triggers.

    When the restore is `ready` the operator annotates the cluster with
    `percona.com/resync-pbm`, recreates the StatefulSets and, once the cluster is
    `ready` again, resyncs PBM under `percona.com/resync-in-progress`. The wait ends
    when the cluster is `ready` and both annotations are gone. While volumes reattach
    the cluster can report `error`; that fails only after `error_grace` seconds in a
    row. A cluster that is `ready` but keeps a resync annotation for `resync_timeout`
    seconds fails too: the operator does not retry a failed resync, its log says why.
    """

    MAX_EMPTY_READS = 6

    wait_restore(restore_name, cluster_name, "ready", wait_consistency=False, timeout=timeout)
    state, resyncing, _ = retry(
        lambda: _psmdb(cluster_name),
        max_attempts=MAX_EMPTY_READS,
        delay=5,
        condition=lambda result: result[0] != "",
    )

    logger.info(
        f"Waiting for {cluster_name} to be rebuilt and resynced after {restore_name} "
        f"(state: {state}, resync annotations: {sorted(resyncing) or 'none'})"
    )
    deadline = time.monotonic() + timeout
    error_since: float | None = None
    ready_since: float | None = None
    empty_reads = 0
    state = ""
    while time.monotonic() < deadline:
        state, resyncing, stderr = _psmdb(cluster_name)
        if not state:
            empty_reads += 1
            assert empty_reads < MAX_EMPTY_READS, (
                f"psmdb/{cluster_name} could not be read {empty_reads} times in a row after the "
                f"physical restore {restore_name}: {stderr}"
            )
            time.sleep(10)
            continue
        empty_reads = 0

        if state == "ready" and not resyncing:
            logger.info(f"{cluster_name} is ready and PBM is resynced")
            wait_for_pbm_operations(cluster_name)
            return
        if state == "ready":
            ready_since = ready_since or time.monotonic()
            assert time.monotonic() - ready_since < resync_timeout, (
                f"{cluster_name} has been ready for {resync_timeout}s after the physical restore "
                f"{restore_name} but still carries {sorted(resyncing)}: the PBM resync did not "
                "finish, see the operator log"
            )
        else:
            ready_since = None
        if state == "error":
            error_since = error_since or time.monotonic()
            if time.monotonic() - error_since >= error_grace:
                message = kubectl_bin(
                    "get", "psmdb", cluster_name, "-o", "jsonpath={.status.message}", check=False
                ).strip()
                raise AssertionError(
                    f"{cluster_name} has been in error state for {error_grace}s after the "
                    f"physical restore {restore_name}: {message}"
                )
        else:
            error_since = None
        time.sleep(10)

    raise TimeoutError(
        f"Timeout after {timeout}s waiting for {cluster_name} to be ready after the physical "
        f"restore {restore_name}. Last state: {state or 'unknown'}, "
        f"resync annotations: {sorted(resyncing)}"
    )
