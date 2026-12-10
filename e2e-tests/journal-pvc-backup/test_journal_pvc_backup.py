import json
import os
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any

import pytest
from lib.config import apply_cluster
from lib.journal_storage import (
    CLUSTER,
    DATA_CLAIM,
    DATA_DIR,
    JOURNAL_CLAIM,
    JOURNAL_DIR,
    RS,
    SNAPSHOT_CLASS_FILES,
    journal_files,
    member_seed_count,
    mount_device,
    pods,
    pvc_field,
    seed_count,
    sts_claims,
    wait_cr_ready,
    wait_pbm_idle,
)
from lib.kubectl import detect_platform, kubectl_bin, wait_cluster_consistency, wait_for_running
from lib.mongo import MongoManager
from lib.utils import Paths


@dataclass(frozen=True)
class JournalPVCBackupConfig:
    namespace: str
    cluster: str


class TestJournalPVCBackup:
    """Back up and restore a cluster with the WiredTiger journal on its own PVC."""

    @pytest.fixture(scope="class", autouse=True)
    @classmethod
    def config(cls, create_infra: Callable[[str], str]) -> JournalPVCBackupConfig:
        return JournalPVCBackupConfig(
            namespace=create_infra("journal-pvc-backup"), cluster=CLUSTER
        )

    @pytest.fixture(scope="class", autouse=True)
    @classmethod
    def setup_tests(
        cls, config: JournalPVCBackupConfig, test_paths: Paths, deploy_s3_storage: Any
    ) -> None:
        kubectl_bin(
            "apply",
            "-f",
            f"{test_paths['conf_dir']}/secrets.yml",
            "-f",
            f"{test_paths['conf_dir']}/s3-secret.yml",
        )

    @pytest.mark.dependency()
    def test_create_cluster(self, test_paths: Paths) -> None:
        """A cluster created with journalStorage keeps the journal on its own volume."""
        apply_cluster(f"{test_paths['test_dir']}/conf/some-name.yml")
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        assert sorted(sts_claims()) == sorted([DATA_CLAIM, JOURNAL_CLAIM])
        for pod in pods():
            assert mount_device(pod, JOURNAL_DIR) != mount_device(pod, DATA_DIR), (
                f"{pod} must have the journal on its own volume"
            )

    @pytest.mark.dependency(depends=["TestJournalPVCBackup::test_create_cluster"])
    def test_seed_data(self, config: JournalPVCBackupConfig, psmdb_client: MongoManager) -> None:
        """Write 100 journal-committed documents."""
        admin_uri = f"userAdmin:userAdmin123456@{CLUSTER}-{RS}.{config.namespace}"
        psmdb_client.run_mongosh(
            "db.createUser({user:'testWriter',pwd:'testWriter123456',"
            "roles:[{db:'journalStorage',role:'readWrite'}]})",
            admin_uri,
            driver="mongodb",
        )

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        payload = "x" * 1024
        for i in range(100):
            psmdb_client.run_mongosh(
                f"db.getSiblingDB('journalStorage').seedData.insertOne("
                f"{{idx: {i}, payload: '{payload}'}}, "
                "{writeConcern: {w: 'majority', j: true}})",
                uri,
                driver="mongodb",
            )
        assert seed_count(psmdb_client, config.namespace) == "100"

    @pytest.mark.dependency(depends=["TestJournalPVCBackup::test_seed_data"])
    def test_physical_backup_and_restore(
        self, config: JournalPVCBackupConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """A physical backup taken with the journal on its own PVC restores the data."""
        backup = "journal-physical"
        kubectl_bin(
            "apply",
            "-f",
            "-",
            input_data=json.dumps(
                {
                    "apiVersion": "psmdb.percona.com/v1",
                    "kind": "PerconaServerMongoDBBackup",
                    "metadata": {"name": backup, "finalizers": ["percona.com/delete-backup"]},
                    "spec": {
                        "type": "physical",
                        "clusterName": CLUSTER,
                        "storageName": "local-s3",
                    },
                }
            ),
        )
        wait_cr_ready("psmdb-backup", backup)

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        psmdb_client.run_mongosh(
            "db.getSiblingDB('journalStorage').seedData.insertOne({idx: 100}, {writeConcern: {w: 'majority', j: true}})",
            uri,
            driver="mongodb",
        )
        assert seed_count(psmdb_client, config.namespace) == "101"

        restore = f"restore-{backup}"
        kubectl_bin(
            "apply",
            "-f",
            "-",
            input_data=json.dumps(
                {
                    "apiVersion": "psmdb.percona.com/v1",
                    "kind": "PerconaServerMongoDBRestore",
                    "metadata": {"name": restore},
                    "spec": {"clusterName": CLUSTER, "backupName": backup},
                }
            ),
        )
        wait_cr_ready("psmdb-restore", restore, max_attempts=180)
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        assert seed_count(psmdb_client, config.namespace) == "100"
        for pod in pods():
            assert mount_device(pod, JOURNAL_DIR) != mount_device(pod, DATA_DIR), (
                f"{pod} lost the journal volume after the restore"
            )
            assert any(f.startswith("WiredTigerLog") for f in journal_files(pod))

    @pytest.mark.dependency(depends=["TestJournalPVCBackup::test_physical_backup_and_restore"])
    def test_snapshot_backup_and_restore(
        self, config: JournalPVCBackupConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """A snapshot restore brings back the journal, so writes after the last checkpoint survive."""
        platform = os.environ.get("PLATFORM") or detect_platform()
        if platform not in SNAPSHOT_CLASS_FILES:
            pytest.skip(f"volume snapshots are not configured for platform {platform}")

        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/{SNAPSHOT_CLASS_FILES[platform]}")
        snapshot_class = kubectl_bin(
            "get", "volumesnapshotclass", "-o", "jsonpath={.items[0].metadata.name}"
        ).strip()
        wait_pbm_idle()

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        psmdb_client.run_mongosh(
            "db.getSiblingDB('journalStorage').seedData.insertOne({idx: 101}, {writeConcern: {w: 'majority', j: true}})",
            uri,
            driver="mongodb",
        )
        assert seed_count(psmdb_client, config.namespace) == "101"

        backup = "journal-snapshot"
        kubectl_bin(
            "apply",
            "-f",
            "-",
            input_data=json.dumps(
                {
                    "apiVersion": "psmdb.percona.com/v1",
                    "kind": "PerconaServerMongoDBBackup",
                    "metadata": {"name": backup, "finalizers": ["percona.com/delete-backup"]},
                    "spec": {
                        "type": "external",
                        "clusterName": CLUSTER,
                        "volumeSnapshotClass": snapshot_class,
                    },
                }
            ),
        )
        wait_cr_ready("psmdb-backup", backup)
        journal_snapshot = kubectl_bin(
            "get",
            "psmdb-backup",
            backup,
            "-o",
            "jsonpath={.status.snapshots[0].journalSnapshotName}",
        ).strip()
        assert journal_snapshot, "the backup did not snapshot the journal volume"

        psmdb_client.run_mongosh(
            "db.getSiblingDB('journalStorage').seedData.insertMany("
            "Array.from({length: 1000}, (_, i) => ({idx: 1000 + i})), {writeConcern: {w: 'majority', j: true}});"
            "db.getSiblingDB('journalStorage').seedData.drop()",
            uri,
            driver="mongodb",
        )
        assert seed_count(psmdb_client, config.namespace) == "0"

        restore = f"restore-{backup}"
        kubectl_bin(
            "apply",
            "-f",
            "-",
            input_data=json.dumps(
                {
                    "apiVersion": "psmdb.percona.com/v1",
                    "kind": "PerconaServerMongoDBRestore",
                    "metadata": {"name": restore},
                    "spec": {"clusterName": CLUSTER, "backupName": backup},
                }
            ),
        )
        wait_cr_ready("psmdb-restore", restore, max_attempts=180)
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        for pod in pods():
            source = pvc_field(f"{JOURNAL_CLAIM}-{pod}", "{.spec.dataSource.name}")
            assert source == journal_snapshot, (
                f"{pod} journal PVC was restored from {source!r}, expected {journal_snapshot}"
            )
            assert mount_device(pod, JOURNAL_DIR) != mount_device(pod, DATA_DIR), (
                f"{pod} lost the journal volume after the snapshot restore"
            )
            count = member_seed_count(psmdb_client, config.namespace, pod)
            assert count == "101", (
                f"{pod} has {count} documents after the snapshot restore, expected 101"
            )
