#!/usr/bin/env python3

import hashlib
import json
import logging
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path

import pytest
import yaml
from lib.backup import get_backup_snapshots, wait_backup
from lib.config import apply_cluster
from lib.kubectl import kubectl_bin
from lib.mongo import MongoManager
from lib.snapshot_backup import (
    CONFIGSVR_REPLSET_NAME,
    check_data,
    check_recovery,
    drop_test_collection,
    run_restore,
    run_snapshot_backup,
    setup_snapshot_tests,
    wait_cluster_started,
    write_test_data,
)
from lib.utils import Paths, retry

logger = logging.getLogger(__name__)

# The cross-cluster restore (demand-backup-snapshot-cross-cluster) and the encrypted cluster
# (demand-backup-snapshot-encrypted) are separate tests, so that each runs in under 25 minutes.


@dataclass(frozen=True)
class DemandBackupSnapshotConfig:
    namespace: str
    cluster: str
    backup: str


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> DemandBackupSnapshotConfig:
    """Configuration for tests"""
    return DemandBackupSnapshotConfig(
        namespace=create_infra("demand-backup-snapshot"),
        cluster="some-name",
        backup="backup-snapshot",
    )


@pytest.fixture(scope="class", autouse=True)
def setup_tests(
    test_paths: Paths, config: DemandBackupSnapshotConfig, deploy_s3_storage: None
) -> None:
    """Setup test environment"""
    setup_snapshot_tests(test_paths, config.namespace)


class TestDemandBackupSnapshot:
    """Snapshot backup and restore of a sharded cluster with a custom configsvr name"""

    @pytest.mark.dependency()
    def test_create_cluster(self, config: DemandBackupSnapshotConfig, test_paths: Paths) -> None:
        """Create the unencrypted cluster and wait for every component"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{config.cluster}.yml")
        wait_cluster_started(config.cluster)

    @pytest.mark.dependency(depends=["TestDemandBackupSnapshot::test_create_cluster"])
    def test_write_data(
        self,
        config: DemandBackupSnapshotConfig,
        test_paths: Paths,
        psmdb_client_tls: MongoManager,
    ) -> None:
        """Write test data and read it back"""
        write_test_data(psmdb_client_tls, config.cluster, config.namespace)
        check_data(psmdb_client_tls, config.cluster, config.namespace, test_paths["test_dir"])

    @pytest.mark.dependency(depends=["TestDemandBackupSnapshot::test_write_data"])
    def test_cancel_backup(self, config: DemandBackupSnapshotConfig, test_paths: Paths) -> None:
        """Cancel a pending snapshot backup and retain its lease until cleanup finishes."""
        backup_name = "backup-snapshot-canceled"
        # Match naming.VolumeSnapshotName so the operator reuses our pending snapshot.
        snapshot_hash = hashlib.md5(
            f"{config.cluster}{backup_name}rs0".encode(), usedforsecurity=False
        ).hexdigest()[:5]
        pending_snapshot = f"{backup_name}-rs0-{snapshot_hash}"
        pending_content = f"{config.namespace}-{pending_snapshot}"
        lease_name = f"psmdb-{config.cluster}-backup-lock"

        def release_pending_snapshot() -> None:
            raw = kubectl_bin(
                "get", "volumesnapshot", pending_snapshot, "--ignore-not-found", "-o", "json"
            )
            if not raw.strip():
                return
            metadata = json.loads(raw)["metadata"]
            patch = {
                "metadata": {
                    "resourceVersion": metadata["resourceVersion"],
                    "finalizers": [
                        finalizer
                        for finalizer in metadata.get("finalizers", [])
                        if finalizer != "e2e.percona.com/hold-snapshot"
                    ],
                }
            }
            kubectl_bin(
                "patch",
                "volumesnapshot",
                pending_snapshot,
                "--type=merge",
                "-p",
                json.dumps(patch),
            )

        try:
            content = yaml.safe_load(
                Path(f"{test_paths['test_dir']}/conf/pending-snapshot-content.yml").read_text()
            )
            content["metadata"]["name"] = pending_content
            content["spec"]["source"]["snapshotHandle"] = pending_content
            content["spec"]["volumeSnapshotRef"].update(
                name=pending_snapshot, namespace=config.namespace
            )
            kubectl_bin("create", "-f", "-", input_data=yaml.dump(content))

            snapshot = yaml.safe_load(
                Path(f"{test_paths['test_dir']}/conf/pending-snapshot.yml").read_text()
            )
            snapshot["metadata"].update(name=pending_snapshot, namespace=config.namespace)
            snapshot["spec"]["source"]["volumeSnapshotContentName"] = pending_content
            kubectl_bin("create", "-f", "-", input_data=yaml.dump(snapshot))

            run_snapshot_backup(test_paths["test_dir"], backup_name, config.cluster)
            wait_backup(backup_name, "running")
            snapshots = get_backup_snapshots(backup_name)
            assert snapshots, "Expected snapshots to be recorded before cancellation"
            assert pending_snapshot in {item["snapshotName"] for item in snapshots}, (
                f"Backup did not reuse the pending snapshot {pending_snapshot}: {snapshots}"
            )

            kubectl_bin("annotate", "psmdb-backup", backup_name, "percona.com/cancel-backup=true")
            wait_backup(backup_name, "canceling")
            kubectl_bin(
                "wait",
                "--for=jsonpath={.metadata.deletionTimestamp}",
                f"volumesnapshot/{pending_snapshot}",
                "--timeout=120s",
            )
            kubectl_bin("get", "lease", lease_name)

            retry(release_pending_snapshot)
            wait_backup(backup_name, "canceled")
            status = json.loads(kubectl_bin("get", "psmdb-backup", backup_name, "-o", "json"))[
                "status"
            ]
            assert not status.get("error"), status
            assert not status.get("snapshots"), status
            pbm_backup = json.loads(
                kubectl_bin(
                    "exec",
                    f"{config.cluster}-rs0-0",
                    "-c",
                    "backup-agent",
                    "--",
                    "pbm",
                    "describe-backup",
                    status["pbmName"],
                    "-o",
                    "json",
                )
            )
            assert pbm_backup["status"] == "canceled", pbm_backup

            for item in snapshots:
                assert not kubectl_bin(
                    "get",
                    "volumesnapshot",
                    item["snapshotName"],
                    "--ignore-not-found",
                    "-o",
                    "name",
                ).strip(), f"Snapshot {item['snapshotName']} still exists after cancellation"
            kubectl_bin("wait", "--for=delete", f"lease/{lease_name}", "--timeout=60s")
        finally:
            try:
                retry(release_pending_snapshot)
            except Exception:
                logger.exception("Failed to release the pending snapshot finalizer")
            for resource, name in (
                ("volumesnapshot", pending_snapshot),
                ("volumesnapshotcontent", pending_content),
            ):
                kubectl_bin(
                    "delete", resource, name, "--ignore-not-found", "--wait=false", check=False
                )

    @pytest.mark.dependency(depends=["TestDemandBackupSnapshot::test_cancel_backup"])
    def test_backup(self, config: DemandBackupSnapshotConfig, test_paths: Paths) -> None:
        """Take a snapshot backup, keyed by the MongoDB replset names"""
        run_snapshot_backup(test_paths["test_dir"], config.backup, config.cluster)
        wait_backup(config.backup)

        replsets = {snapshot["replsetName"] for snapshot in get_backup_snapshots(config.backup)}
        assert replsets == {"rs0", CONFIGSVR_REPLSET_NAME}, (
            f"expected snapshots for rs0 and {CONFIGSVR_REPLSET_NAME}, got {sorted(replsets)}"
        )

    @pytest.mark.dependency(depends=["TestDemandBackupSnapshot::test_backup"])
    def test_restore(
        self,
        config: DemandBackupSnapshotConfig,
        test_paths: Paths,
        psmdb_client_tls: MongoManager,
    ) -> None:
        """Drop the collection and restore it from the snapshot"""
        drop_test_collection(psmdb_client_tls, config.cluster, config.namespace)

        restore_name = run_restore(test_paths["test_dir"], config.backup, config.cluster)
        check_recovery(
            psmdb_client_tls,
            restore_name,
            config.cluster,
            config.namespace,
            test_paths["test_dir"],
        )
