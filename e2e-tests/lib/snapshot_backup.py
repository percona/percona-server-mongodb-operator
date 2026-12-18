"""Steps shared by the demand-backup-snapshot tests: snapshot backups and restores of a sharded
cluster whose config server runs under a custom replSetName."""

import logging
import time
from pathlib import Path

import yaml

from lib.backup import (
    deploy_volume_snapshot_class,
    get_backup_snapshots,
    get_volume_snapshot_class,
    wait_for_pbm_operations,
    wait_restore,
)
from lib.kubectl import kubectl_bin, wait_cluster_consistency, wait_for_running
from lib.mongo import MongoManager
from lib.secrets import apply_s3_storage_secrets
from lib.utils import Paths, retry

logger = logging.getLogger(__name__)

# The config server keeps the spec name "cfg", but runs under this replSetName, so
# PBM records its snapshot under "csReplSet". Restore has to resolve the snapshot by
# the MongoDB name; looking it up by the spec name finds nothing.
CONFIGSVR_REPLSET_NAME = "csReplSet"

# Agents need a moment after startup before their resync shows up as a PBM operation.
RESYNC_START_DELAY = 60


def wait_cluster_started(cluster: str) -> None:
    """Wait for every component, then for the PBM resync to settle."""
    wait_for_running(f"{cluster}-rs0", 3)
    wait_for_running(f"{cluster}-cfg", 3, False)
    wait_for_running(f"{cluster}-mongos", 1)
    wait_cluster_consistency(cluster)

    time.sleep(RESYNC_START_DELAY)
    wait_for_pbm_operations(cluster)


def mongos_uri(user: str, password: str, cluster: str, namespace: str) -> str:
    return f"{user}:{password}@{cluster}-mongos.{namespace}"


def write_test_data(client: MongoManager, cluster: str, namespace: str) -> None:
    """Create the app user and insert the test document through mongos."""
    client.run_mongosh(
        'db.createUser({user:"myApp",pwd:"myPass",roles:[{db:"myApp",role:"readWrite"}]})',
        mongos_uri("userAdmin", "userAdmin123456", cluster, namespace),
        driver="mongodb",
        replica_set="",
    )

    retry(
        lambda: client.run_mongosh(
            "db.getSiblingDB('myApp').test.insertOne({ x: 100500 })",
            mongos_uri("myApp", "myPass", cluster, namespace),
            driver="mongodb",
            replica_set="",
        ),
        condition=lambda result: "acknowledged: true" in result,
    )


def check_data(client: MongoManager, cluster: str, namespace: str, test_dir: str) -> None:
    """Read the test document through mongos and from each shard member."""
    expected = f"{test_dir}/compare/find.json"

    client.compare_mongo_cmd(
        "find({}, { _id: 0 }).toArray()",
        mongos_uri("myApp", "myPass", cluster, namespace),
        test_file=expected,
        replica_set="",
    )

    # myApp lives on the config servers, so shard members are read as a system user.
    for i in range(3):
        client.compare_mongo_cmd(
            "find({}, { _id: 0 }).toArray()",
            f"databaseAdmin:databaseAdmin123456@{cluster}-rs0-{i}.{cluster}-rs0.{namespace}",
            test_file=expected,
        )


def drop_test_collection(client: MongoManager, cluster: str, namespace: str) -> None:
    client.run_mongosh(
        "db.getSiblingDB('myApp').test.drop()",
        mongos_uri("myApp", "myPass", cluster, namespace),
        driver="mongodb",
        replica_set="",
    )


def run_snapshot_backup(test_dir: str, backup_name: str, cluster: str) -> None:
    manifest = yaml.safe_load(Path(f"{test_dir}/conf/backup.yml").read_text())
    manifest["metadata"]["name"] = backup_name
    manifest["spec"]["clusterName"] = cluster
    manifest["spec"]["volumeSnapshotClass"] = get_volume_snapshot_class()

    logger.info(f"Running snapshot backup {backup_name}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(manifest))


def run_restore(test_dir: str, backup_name: str, cluster: str) -> str:
    manifest = yaml.safe_load(Path(f"{test_dir}/conf/restore.yml").read_text())
    restore_name = f"restore-{backup_name}"
    manifest["metadata"]["name"] = restore_name
    manifest["spec"]["clusterName"] = cluster
    manifest["spec"]["backupName"] = backup_name

    logger.info(f"Running restore {restore_name}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(manifest))
    return restore_name


def run_restore_backupsource(test_dir: str, backup_name: str, target_cluster: str) -> str:
    manifest = yaml.safe_load(Path(f"{test_dir}/conf/restore-backupsource.yml").read_text())
    restore_name = f"restore-backupsource-{backup_name}"
    manifest["metadata"]["name"] = restore_name
    manifest["spec"]["clusterName"] = target_cluster
    manifest["spec"]["backupSource"]["snapshots"] = get_backup_snapshots(backup_name)

    logger.info(f"Running cross-cluster restore {restore_name} to {target_cluster}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(manifest))
    return restore_name


def check_recovery(
    client: MongoManager, restore_name: str, cluster: str, namespace: str, test_dir: str
) -> None:
    """Wait for the restore, then check the cluster is back up and data is there."""
    wait_restore(restore_name, cluster, "ready", True, 3000)

    wait_cluster_consistency(cluster)
    wait_for_pbm_operations(cluster)

    check_data(client, cluster, namespace, test_dir)


def setup_snapshot_tests(test_paths: Paths, namespace: str) -> None:
    """Storage secrets, the VolumeSnapshotClass and the users secret of the test."""
    apply_s3_storage_secrets(test_paths["conf_dir"])
    deploy_volume_snapshot_class(test_paths["conf_dir"], namespace)
    kubectl_bin("apply", "-f", f"{test_paths['test_dir']}/conf/secrets.yml")
