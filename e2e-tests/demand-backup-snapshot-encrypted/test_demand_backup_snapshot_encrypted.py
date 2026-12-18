#!/usr/bin/env python3

from collections.abc import Callable
from dataclasses import dataclass

import pytest
from lib.backup import wait_backup
from lib.config import apply_cluster
from lib.mongo import MongoManager
from lib.snapshot_backup import (
    check_data,
    check_recovery,
    drop_test_collection,
    run_restore,
    run_snapshot_backup,
    setup_snapshot_tests,
    wait_cluster_started,
    write_test_data,
)
from lib.utils import Paths


@dataclass(frozen=True)
class EncryptedConfig:
    namespace: str
    cluster: str
    backup: str


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> EncryptedConfig:
    """Configuration for tests"""
    return EncryptedConfig(
        namespace=create_infra("demand-backup-snapshot-encrypted"),
        cluster="some-name",
        backup="backup-snapshot-encrypted",
    )


@pytest.fixture(scope="class", autouse=True)
def setup_tests(test_paths: Paths, config: EncryptedConfig, deploy_s3_storage: None) -> None:
    """Setup test environment"""
    setup_snapshot_tests(test_paths, config.namespace)


class TestDemandBackupSnapshotEncrypted:
    """Snapshot backup and restore of a sharded cluster with encryption at rest"""

    @pytest.mark.dependency()
    def test_create_encrypted_cluster(
        self, config: EncryptedConfig, test_paths: Paths, psmdb_client_tls: MongoManager
    ) -> None:
        """Create the cluster with encryption at rest and write test data"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{config.cluster}-encrypted.yml")
        wait_cluster_started(config.cluster)

        write_test_data(psmdb_client_tls, config.cluster, config.namespace)
        check_data(psmdb_client_tls, config.cluster, config.namespace, test_paths["test_dir"])

    @pytest.mark.dependency(
        depends=["TestDemandBackupSnapshotEncrypted::test_create_encrypted_cluster"]
    )
    def test_encrypted_backup_and_restore(
        self, config: EncryptedConfig, test_paths: Paths, psmdb_client_tls: MongoManager
    ) -> None:
        """Take and restore a snapshot backup of the encrypted cluster"""
        run_snapshot_backup(test_paths["test_dir"], config.backup, config.cluster)
        wait_backup(config.backup)

        drop_test_collection(psmdb_client_tls, config.cluster, config.namespace)

        restore_name = run_restore(test_paths["test_dir"], config.backup, config.cluster)
        check_recovery(
            psmdb_client_tls,
            restore_name,
            config.cluster,
            config.namespace,
            test_paths["test_dir"],
        )
