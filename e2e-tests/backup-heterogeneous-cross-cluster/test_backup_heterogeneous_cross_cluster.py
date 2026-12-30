#!/usr/bin/env python3

import json
import logging
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import ClassVar

import pytest
import yaml
from lib import backup, instances
from lib.config import apply_cluster
from lib.kubectl import kubectl_bin, wait_cluster_observed, wait_for_running
from lib.mongo import MongoManager, data_members
from lib.utils import Paths

logger = logging.getLogger(__name__)

# Cluster names, also the prefixes of their backups in the bucket.
INSTANCES = "instances"
LEGACY = "legacy"

TASK = "every-min"


@dataclass(frozen=True)
class CrossClusterConfig:
    namespace: str


@dataclass(frozen=True)
class RestorePoint:
    """A backup of one cluster and a time after it, for a restore to the other cluster."""

    cluster: str
    destination: str
    pitr_date: str


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> CrossClusterConfig:
    """Configuration for tests"""
    return CrossClusterConfig(namespace=create_infra("backup-heterogeneous-cross-cluster"))


@pytest.fixture(scope="class", autouse=True)
def setup_tests(config: CrossClusterConfig, test_paths: Paths, deploy_s3_storage: None) -> None:
    """Deploy the S3 fixture, then the secrets the clusters and PBM need"""
    for secret in ("secrets.yml", "s3-secret.yml"):
        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/{secret}")


class State:
    """Restore points by source cluster, set by the backup steps and read by the restores."""

    restore_points: ClassVar[dict[str, RestorePoint]] = {}


def data_pods(cluster: str) -> list[str]:
    """Data-bearing pods of a cluster, in either CR format."""
    if cluster == INSTANCES:
        groups = instances.read_instance_groups(cluster)
        return [pod for group in groups if group.data_bearing for pod in group.pods]
    return [f"{cluster}-rs0-{member}" for member in data_members(cluster)]


def app_uri(config: CrossClusterConfig, cluster: str) -> str:
    return f"myApp:myPass@{cluster}-rs0.{config.namespace}"


def insert(client: MongoManager, config: CrossClusterConfig, cluster: str, x: int) -> None:
    client.run_mongosh(
        f"db.getSiblingDB('myApp').test.insertOne({{ x: {x} }})", app_uri(config, cluster)
    )


def read_back(
    client: MongoManager,
    config: CrossClusterConfig,
    test_paths: Paths,
    cluster: str,
    expected: str,
) -> None:
    """Every data member of the cluster holds exactly the expected documents."""
    for pod in data_pods(cluster):
        client.compare_mongo_cmd(
            "find({}, { _id: 0 }).sort({ x: 1 }).toArray()",
            f"myApp:myPass@{pod}.{cluster}-rs0.{config.namespace}",
            test_file=f"{test_paths['test_dir']}/compare/{expected}",
            direct=True,
        )


def last_write_ts(client: MongoManager, config: CrossClusterConfig, cluster: str) -> int:
    """Seconds of the primary's last oplog entry."""
    out = client.run_mongosh(
        "EJSON.stringify(db.hello().lastWrite.opTime.ts)", app_uri(config, cluster)
    )
    return int(json.loads(out)["$timestamp"]["t"])


def server_time(client: MongoManager, config: CrossClusterConfig, cluster: str) -> int:
    out = client.run_mongosh(
        "Math.floor(db.hello().localTime.getTime() / 1000)", app_uri(config, cluster)
    )
    return int(out)


def write_around_target(
    client: MongoManager, config: CrossClusterConfig, cluster: str, before: int, after: int
) -> str:
    """Insert `before`, pick a PITR target, insert `after`, and return the target.

    The target comes from the primary's clock and not from this machine's, so a
    clock difference cannot move it to the wrong side of a write.
    """
    insert(client, config, cluster, before)
    target = last_write_ts(client, config, cluster) + 1

    instances.wait_until(
        f"the clock of {cluster} to pass the PITR target",
        lambda: server_time(client, config, cluster) > target,
        timeout=60,
        interval=1,
    )
    insert(client, config, cluster, after)

    backup.wait_for_oplog_past(backup.pbm_agent_pod(cluster), target)
    return backup.format_pitr_date(target)


def set_backup_tasks(tasks: list[dict[str, object]]) -> None:
    kubectl_bin(
        "patch",
        "psmdb",
        INSTANCES,
        "--type=merge",
        "-p",
        json.dumps({"spec": {"backup": {"tasks": tasks}}}),
    )


def scheduled_backups() -> list[str]:
    """Backups the schedule created for the instances[] cluster, oldest first."""
    return kubectl_bin(
        "get",
        "psmdb-backup",
        "-l",
        f"percona.com/backup-ancestor={TASK},percona.com/cluster={INSTANCES}",
        "--sort-by=.metadata.creationTimestamp",
        "-o",
        "jsonpath={.items[*].metadata.name}",
    ).split()


def restore_to(test_paths: Paths, target: str, point: RestorePoint) -> None:
    """Restore another cluster's backup and oplog to `target` and wait for it."""
    manifest = Path(test_paths["test_dir"]) / "conf" / "restore-backupsource.yml"
    doc = yaml.safe_load(manifest.read_text())
    name = f"restore-{point.cluster}-to-{target}"
    doc["metadata"]["name"] = name
    doc["spec"]["clusterName"] = target
    doc["spec"]["pitr"]["date"] = point.pitr_date
    doc["spec"]["backupSource"]["destination"] = point.destination
    doc["spec"]["backupSource"]["s3"]["prefix"] = point.cluster

    logger.info(f"Running {name}: {point}")
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(doc))
    backup.wait_restore(name, target)
    backup.wait_for_pbm_operations(target)


class TestBackupHeterogeneousCrossCluster:
    """Restore a backup and the oplog of an instances[] cluster to a cluster in the
    old CR format, and the reverse"""

    @pytest.mark.dependency()
    def test_create_clusters(self, test_paths: Paths) -> None:
        """Create both clusters and wait for a pbm-agent on every data member"""
        for cluster in (INSTANCES, LEGACY):
            apply_cluster(f"{test_paths['test_dir']}/conf/{cluster}.yml")

        instances.wait_for_instances_running(INSTANCES)
        wait_for_running(f"{LEGACY}-rs0", 3)

        for cluster in (INSTANCES, LEGACY):
            for pod in data_pods(cluster):
                backup.wait_backup_agent(pod)

    @pytest.mark.dependency(depends=["TestBackupHeterogeneousCrossCluster::test_create_clusters"])
    def test_scheduled_backup_of_instances(
        self, config: CrossClusterConfig, psmdb_client: MongoManager
    ) -> None:
        """The schedule makes a backup of the instances[] cluster, PITR covers later writes"""
        psmdb_client.run_mongosh(
            'db.createUser({user:"myApp",pwd:"myPass",roles:[{db:"myApp",role:"readWrite"}]})',
            f"userAdmin:userAdmin123456@{INSTANCES}-rs0.{config.namespace}",
        )
        insert(psmdb_client, config, INSTANCES, 100500)

        assert not scheduled_backups()
        set_backup_tasks(
            [
                {
                    "name": TASK,
                    "enabled": True,
                    "schedule": "* * * * *",
                    "storageName": "local-s3",
                    "compressionType": "gzip",
                }
            ]
        )
        instances.wait_until(
            f"the task {TASK} to create a backup", lambda: bool(scheduled_backups()), timeout=180
        )

        # One backup is enough. A second one can start before the operator sees
        # the change, so wait for all of them.
        set_backup_tasks([])
        name = scheduled_backups()[0]
        backup.wait_backup(name)
        wait_cluster_observed(INSTANCES)
        for other in scheduled_backups():
            backup.wait_backup(other)

        assert backup.backup_field(name, ".status.type") == "logical"
        destination = backup.backup_field(name, ".status.destination")
        assert destination.startswith(f"s3://operator-testing/{INSTANCES}/"), destination

        State.restore_points[INSTANCES] = RestorePoint(
            cluster=INSTANCES,
            destination=destination,
            pitr_date=write_around_target(psmdb_client, config, INSTANCES, 100501, 100502),
        )

    @pytest.mark.dependency(
        depends=["TestBackupHeterogeneousCrossCluster::test_scheduled_backup_of_instances"]
    )
    def test_restore_instances_to_legacy(
        self, config: CrossClusterConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """The old-format cluster gets the data up to the target and nothing after it"""
        restore_to(test_paths, LEGACY, State.restore_points[INSTANCES])

        # 100500 comes from the backup, 100501 from the oplog, 100502 is after
        # the target. The myApp user comes from the backup too.
        read_back(psmdb_client, config, test_paths, LEGACY, "find-to-legacy.json")

    @pytest.mark.dependency(
        depends=["TestBackupHeterogeneousCrossCluster::test_restore_instances_to_legacy"]
    )
    def test_backup_of_legacy(
        self, config: CrossClusterConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """Back up the old-format cluster with documents the other one never had"""
        insert(psmdb_client, config, LEGACY, 100503)

        name = backup.run_backup(
            test_paths["test_dir"], "local-s3", "backup-legacy", cluster_name=LEGACY
        )
        backup.wait_backup(name)
        destination = backup.backup_field(name, ".status.destination")
        assert destination.startswith(f"s3://operator-testing/{LEGACY}/"), destination

        State.restore_points[LEGACY] = RestorePoint(
            cluster=LEGACY,
            destination=destination,
            pitr_date=write_around_target(psmdb_client, config, LEGACY, 100504, 100505),
        )

    @pytest.mark.dependency(depends=["TestBackupHeterogeneousCrossCluster::test_backup_of_legacy"])
    def test_restore_legacy_to_instances(
        self, config: CrossClusterConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """The instances[] cluster gets the old-format cluster's data on every member"""
        restore_to(test_paths, INSTANCES, State.restore_points[LEGACY])

        # 100502 was only in the instances[] cluster, so the restore removes it.
        read_back(psmdb_client, config, test_paths, INSTANCES, "find-to-instances.json")
