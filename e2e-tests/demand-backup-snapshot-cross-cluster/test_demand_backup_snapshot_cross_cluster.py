#!/usr/bin/env python3

from collections.abc import Callable
from dataclasses import dataclass

import pytest
from lib.backup import wait_backup
from lib.config import apply_cluster
from lib.kubectl import kubectl_bin, wait_for_delete
from lib.mongo import MongoManager
from lib.snapshot_backup import (
    check_data,
    check_recovery,
    run_restore_backupsource,
    run_snapshot_backup,
    setup_snapshot_tests,
    wait_cluster_started,
    write_test_data,
)
from lib.utils import Paths


@dataclass(frozen=True)
class CrossClusterConfig:
    namespace: str
    cluster: str
    new_cluster: str
    backup: str


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> CrossClusterConfig:
    """Configuration for tests"""
    return CrossClusterConfig(
        namespace=create_infra("demand-backup-snapshot-cross-cluster"),
        cluster="some-name",
        new_cluster="some-name-new",
        backup="backup-snapshot",
    )


@pytest.fixture(scope="class", autouse=True)
def setup_tests(test_paths: Paths, config: CrossClusterConfig, deploy_s3_storage: None) -> None:
    """Setup test environment"""
    setup_snapshot_tests(test_paths, config.namespace)


class TestDemandBackupSnapshotCrossCluster:
    """Restore a snapshot backup of a sharded cluster into a second cluster through backupSource"""

    @pytest.mark.dependency()
    def test_create_cluster_and_backup(
        self, config: CrossClusterConfig, test_paths: Paths, psmdb_client_tls: MongoManager
    ) -> None:
        """Create the source cluster, write test data and take a snapshot backup"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{config.cluster}.yml")
        wait_cluster_started(config.cluster)

        write_test_data(psmdb_client_tls, config.cluster, config.namespace)
        check_data(psmdb_client_tls, config.cluster, config.namespace, test_paths["test_dir"])

        run_snapshot_backup(test_paths["test_dir"], config.backup, config.cluster)
        wait_backup(config.backup)

    @pytest.mark.dependency(
        depends=["TestDemandBackupSnapshotCrossCluster::test_create_cluster_and_backup"]
    )
    def test_cross_cluster_restore(
        self, config: CrossClusterConfig, test_paths: Paths, psmdb_client_tls: MongoManager
    ) -> None:
        """Restore the snapshot into a second cluster through backupSource"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{config.new_cluster}.yml")
        wait_cluster_started(config.new_cluster)

        restore_name = run_restore_backupsource(
            test_paths["test_dir"], config.backup, config.new_cluster
        )
        check_recovery(
            psmdb_client_tls,
            restore_name,
            config.new_cluster,
            config.namespace,
            test_paths["test_dir"],
        )

        kubectl_bin("delete", "psmdb", config.new_cluster)
        wait_for_delete(f"psmdb/{config.new_cluster}", 600)
