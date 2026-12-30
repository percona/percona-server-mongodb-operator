#!/usr/bin/env python3

import json
import logging
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any

import pytest
from lib import instances
from lib.config import apply_cluster
from lib.kubectl import kubectl_bin, wait_cluster_observed, wait_for_running
from lib.mongo import MongoManager, data_members
from lib.utils import Paths

logger = logging.getLogger(__name__)

CLUSTER = "some-name"
LEGACY_SHARD = "rs0"
INSTANCES_SHARD = "rs1"

# An unsharded database per shard, pinned with primaryShard, and one sharded
# collection that spans both shards.
PINNED_DBS = {LEGACY_SHARD: "onRs0", INSTANCES_SHARD: "onRs1"}
SHARDED_DB = "cities"
SHARDED_DOCS = 1000

FIND = "find({}, { _id: 0 }).toArray()"


@dataclass(frozen=True)
class ShardedConfig:
    namespace: str


@dataclass(frozen=True)
class Workloads:
    """What changes when a pod restarts or a StatefulSet template changes."""

    pods: dict[str, tuple[str, dict[str, int]]]  # pod: (uid, restartCount per container)
    statefulsets: dict[str, tuple[str, str]]  # name: (currentRevision, updateRevision)


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> ShardedConfig:
    """Configuration for tests"""
    return ShardedConfig(namespace=create_infra("heterogeneous-instance-sharded"))


@pytest.fixture(scope="class", autouse=True)
def setup_tests(config: ShardedConfig, test_paths: Paths) -> None:
    """Setup test environment"""
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")


def get_items(kind: str) -> list[dict[str, Any]]:
    """Objects of the cluster, config server and mongos included."""
    out = kubectl_bin("get", kind, "-l", f"{instances.LABEL_INSTANCE}={CLUSTER}", "-o", "json")
    items: list[dict[str, Any]] = json.loads(out)["items"]
    return items


def read_workloads() -> Workloads:
    return Workloads(
        pods={
            pod["metadata"]["name"]: (
                pod["metadata"]["uid"],
                {c["name"]: c["restartCount"] for c in pod["status"]["containerStatuses"]},
            )
            for pod in get_items("pods")
        },
        statefulsets={
            sts["metadata"]["name"]: (
                sts["status"]["currentRevision"],
                sts["status"]["updateRevision"],
            )
            for sts in get_items("sts")
        },
    )


def data_pods(shard: str) -> list[str]:
    """Data-bearing pods of a shard, in either CR format."""
    if shard == INSTANCES_SHARD:
        groups = instances.read_instance_groups(CLUSTER, shard)
        return [pod for group in groups if group.data_bearing for pod in group.pods]
    return [f"{CLUSTER}-{shard}-{member}" for member in data_members(CLUSTER, shard)]


def pod_uri(config: ShardedConfig, shard: str, pod: str) -> str:
    return f"shardReader:shardReader123@{pod}.{CLUSTER}-{shard}.{config.namespace}"


def mongos_uri(config: ShardedConfig, user: str = "myApp", password: str = "myPass") -> str:
    return f"{user}:{password}@{CLUSTER}-mongos.{config.namespace}"


def run_mongos(
    client: MongoManager, config: ShardedConfig, command: str, user: str = "clusterAdmin"
) -> str:
    """Run a command through mongos as a system user."""
    return client.run_mongosh(
        command,
        mongos_uri(config, user, f"{user}123456"),
        "mongodb",
        replica_set="",
        timeout=120,
    ).strip()


def list_shards(client: MongoManager, config: ShardedConfig) -> dict[str, dict[str, Any]]:
    out = run_mongos(client, config, "EJSON.stringify(db.adminCommand({ listShards: 1 }).shards)")
    return {shard["_id"]: shard for shard in json.loads(out)}


def primary_shards(client: MongoManager, config: ShardedConfig) -> dict[str, str]:
    """The primary shard of every pinned database, from the sharding metadata."""
    out = run_mongos(
        client,
        config,
        "EJSON.stringify(db.getSiblingDB('config').databases"
        f".find({{ _id: {{ $in: {json.dumps(list(PINNED_DBS.values()))} }} }}).toArray())",
    )
    return {db["_id"]: db["primary"] for db in json.loads(out)}


def check_through_mongos(
    client: MongoManager, config: ShardedConfig, test_paths: Paths, shard: str
) -> None:
    """The document written to the shard's pinned database is read through mongos."""
    client.compare_mongo_cmd(
        FIND,
        mongos_uri(config),
        database=PINNED_DBS[shard],
        test_file=f"{test_paths['test_dir']}/compare/find-{shard}.json",
        replica_set="",
    )


def check_on_members(
    client: MongoManager,
    config: ShardedConfig,
    test_paths: Paths,
    document: str,
    shard: str,
    pods: list[str] | None = None,
) -> None:
    """Every data member of `shard` holds the document written for shard `document`.

    Pass `pods` for a shard that is no longer in the CR.
    """
    for pod in pods or data_pods(shard):
        client.compare_mongo_cmd(
            FIND,
            pod_uri(config, shard, pod),
            database=PINNED_DBS[document],
            test_file=f"{test_paths['test_dir']}/compare/find-{document}.json",
            direct=True,
        )


def check_sharded_collection(client: MongoManager, config: ShardedConfig) -> None:
    """The sharded collection is complete, and each shard's members agree on their part."""
    count = f"db.getSiblingDB('{SHARDED_DB}').test.countDocuments({{}})"

    total = client.run_mongosh(count, mongos_uri(config), "mongodb", replica_set="").strip()
    assert int(total) == SHARDED_DOCS, f"mongos returns {total} documents of {SHARDED_DOCS}"

    def spread() -> bool:
        parts = {
            shard: {
                pod: int(client.run_mongosh(count, pod_uri(config, shard, pod), direct=True))
                for pod in data_pods(shard)
            }
            for shard in PINNED_DBS
        }
        logger.info(f"documents per member: {parts}")
        sizes = [set(members.values()) for members in parts.values()]
        return (
            all(len(size) == 1 and 0 not in size for size in sizes)
            and sum(size.pop() for size in sizes) == SHARDED_DOCS
        )

    # Members without votes can be behind a majority write for a moment.
    instances.wait_until("both shards to hold their part on every member", spread, timeout=120)


class TestHeterogeneousInstanceSharded:
    """A sharded cluster with one shard in the old CR format and one built from
    instances[]: serve data, scale a group, remove the instances[] shard"""

    @pytest.mark.dependency()
    def test_create_cluster(
        self, config: ShardedConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """Both shards start and are registered with mongos"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{CLUSTER}.yml")
        wait_for_running(f"{CLUSTER}-cfg", 3, False)
        wait_for_running(f"{CLUSTER}-{LEGACY_SHARD}", 3, False)
        instances.wait_for_instances_running(CLUSTER, INSTANCES_SHARD)
        wait_for_running(f"{CLUSTER}-mongos", 1)
        wait_cluster_observed(CLUSTER)

        assert instances.statefulset_names(CLUSTER, INSTANCES_SHARD) == {
            f"{CLUSTER}-{INSTANCES_SHARD}-hot",
            f"{CLUSTER}-{INSTANCES_SHARD}-cold",
        }

        electable = {
            LEGACY_SHARD: data_pods(LEGACY_SHARD),
            INSTANCES_SHARD: [f"{CLUSTER}-{INSTANCES_SHARD}-hot-{i}" for i in range(3)],
        }

        # The operator adds a shard with one seed host, the config server fills
        # in the other members when it discovers them. MongoDB 8.3 lists no state.
        def registered() -> bool:
            shards = list_shards(psmdb_client, config)
            logger.info(f"shards: {shards}")
            return set(shards) == set(electable) and all(
                shards[shard].get("state", 1) == 1
                and not shards[shard].get("draining")
                and all(f"{pod}." in shards[shard]["host"] for pod in pods)
                for shard, pods in electable.items()
            )

        instances.wait_until("both shards to be listed with their members", registered, 180)

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceSharded::test_create_cluster"])
    def test_write_data(
        self, config: ShardedConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """Data written through mongos lands on the right shard and all its members"""
        # A user created through mongos lives on the config servers, so reads
        # from a shard member need a user of that shard. MongoDB 8.0 also wants
        # directShardOperations for them, which databaseAdmin does not have.
        for shard in PINNED_DBS:
            psmdb_client.run_mongosh(
                'db.createUser({user:"shardReader",pwd:"shardReader123",roles:['
                '{db:"admin",role:"readAnyDatabase"},{db:"admin",role:"directShardOperations"}]})',
                f"userAdmin:userAdmin123456@{CLUSTER}-{shard}.{config.namespace}",
                replica_set=shard,
            )

        roles = [{"db": db, "role": "readWrite"} for db in (*PINNED_DBS.values(), SHARDED_DB)]
        run_mongos(
            psmdb_client,
            config,
            f'db.createUser({{user:"myApp",pwd:"myPass",roles:{json.dumps(roles)}}})',
            user="userAdmin",
        )

        for x, (shard, db) in zip((100500, 100501), PINNED_DBS.items(), strict=True):
            run_mongos(
                psmdb_client,
                config,
                f"db.adminCommand({{ enableSharding: '{db}', primaryShard: '{shard}' }})",
            )
            psmdb_client.run_mongosh(
                f"db.getSiblingDB('{db}').test.insertOne({{ x: {x} }})",
                mongos_uri(config),
                "mongodb",
                replica_set="",
            )
        assert primary_shards(psmdb_client, config) == {
            db: shard for shard, db in PINNED_DBS.items()
        }

        # A hashed key splits the empty collection over all shards at once, so
        # there is no balancer round to wait for.
        run_mongos(
            psmdb_client,
            config,
            f"sh.enableSharding('{SHARDED_DB}');"
            f"sh.shardCollection('{SHARDED_DB}.test', {{ _id: 'hashed' }})",
        )
        psmdb_client.run_mongosh(
            f"db.getSiblingDB('{SHARDED_DB}').test.insertMany("
            f"[...Array({SHARDED_DOCS}).keys()].map(i => ({{ _id: i }}))).acknowledged",
            mongos_uri(config),
            "mongodb",
            replica_set="",
        )

        for shard in PINNED_DBS:
            check_through_mongos(psmdb_client, config, test_paths, shard)
            check_on_members(psmdb_client, config, test_paths, document=shard, shard=shard)
        check_sharded_collection(psmdb_client, config)

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceSharded::test_write_data"])
    def test_scale_group(
        self, config: ShardedConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """A new member of the cold group gets the shard's data, nothing restarts"""
        new_pod = f"{CLUSTER}-{INSTANCES_SHARD}-cold-1"
        before = read_workloads()
        assert new_pod not in before.pods

        instances.scale_instance(CLUSTER, "cold", 2, rs=INSTANCES_SHARD)
        instances.wait_for_instances_running(CLUSTER, INSTANCES_SHARD)
        wait_cluster_observed(CLUSTER)

        admin_uri = (
            f"clusterAdmin:clusterAdmin123456@{CLUSTER}-{INSTANCES_SHARD}.{config.namespace}"
        )

        # A pod can be ready before it is a member, so ask the replica set.
        def synced() -> bool:
            out = psmdb_client.run_mongosh(
                "EJSON.stringify(rs.status().members.map(m => [m.name, m.stateStr]))",
                admin_uri,
                replica_set=INSTANCES_SHARD,
            )
            states = {host.split(".")[0]: state for host, state in json.loads(out)}
            logger.info(f"member states: {states}")
            return states.get(new_pod) == "SECONDARY"

        instances.wait_until(f"{new_pod} to finish its initial sync", synced, timeout=180)

        members = instances.member_config(
            psmdb_client.run_mongosh(
                "EJSON.stringify(rs.conf().members)", admin_uri, replica_set=INSTANCES_SHARD
            )
        )
        assert set(members) == set(data_pods(INSTANCES_SHARD))
        assert (members[new_pod]["votes"], members[new_pod]["priority"]) == (0, 0)

        for shard in PINNED_DBS:
            check_through_mongos(psmdb_client, config, test_paths, shard)
            check_on_members(psmdb_client, config, test_paths, document=shard, shard=shard)
        check_sharded_collection(psmdb_client, config)

        after = read_workloads()
        assert set(after.pods) == {*before.pods, new_pod}
        assert {pod: after.pods[pod] for pod in before.pods} == before.pods, (
            "scaling the cold group restarted another pod"
        )
        assert after.statefulsets == before.statefulsets

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceSharded::test_scale_group"])
    def test_remove_shard_with_data_is_refused(
        self, config: ShardedConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """The operator keeps a shard that still has user databases"""
        cr = instances.read_cr(CLUSTER)
        statefulsets = instances.statefulset_names(CLUSTER, INSTANCES_SHARD)
        shard_pods = data_pods(INSTANCES_SHARD)
        index = [rs["name"] for rs in cr["spec"]["replsets"]].index(INSTANCES_SHARD)
        kubectl_bin(
            "patch",
            "psmdb",
            CLUSTER,
            "--type=json",
            "-p",
            json.dumps([{"op": "remove", "path": f"/spec/replsets/{index}"}]),
        )

        # observedGeneration does not move while a reconcile fails, the message
        # is what proves that the operator acted on the change.
        def refused() -> bool:
            message = instances.read_cr(CLUSTER)["status"].get("message", "")
            logger.info(f"status.message: {message}")
            return "rs rs1: non system db found" in message

        instances.wait_until("the operator to refuse to remove rs1", refused, timeout=300)

        assert instances.statefulset_names(CLUSTER, INSTANCES_SHARD) == statefulsets
        shard = list_shards(psmdb_client, config)[INSTANCES_SHARD]
        assert not shard.get("draining"), f"rs1 is draining: {shard}"

        check_through_mongos(psmdb_client, config, test_paths, INSTANCES_SHARD)
        check_on_members(
            psmdb_client, config, test_paths, INSTANCES_SHARD, INSTANCES_SHARD, shard_pods
        )

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceSharded::test_remove_shard_with_data_is_refused"]
    )
    def test_remove_shard(
        self, config: ShardedConfig, test_paths: Paths, psmdb_client: MongoManager
    ) -> None:
        """Once its databases are moved, the shard goes and its data stays"""
        # The sharded collection is dropped, not moved: its database stays on
        # the shard even without chunks, and the operator would refuse that too.
        run_mongos(psmdb_client, config, f"db.getSiblingDB('{SHARDED_DB}').dropDatabase()")
        run_mongos(
            psmdb_client,
            config,
            f"db.adminCommand({{ movePrimary: '{PINNED_DBS[INSTANCES_SHARD]}', "
            f"to: '{LEGACY_SHARD}' }})",
        )

        # The operator retries the removal on its own, with a growing delay.
        def removed() -> bool:
            left = instances.statefulset_names(CLUSTER, INSTANCES_SHARD)
            status = instances.read_cr(CLUSTER)["status"]
            logger.info(f"statefulsets left: {sorted(left)}, message: {status.get('message')}")
            return not left

        instances.wait_until("the statefulsets of rs1 to be deleted", removed, timeout=900)
        instances.wait_until(
            "the pods of rs1 to be deleted",
            lambda: not instances.pod_identities(CLUSTER, INSTANCES_SHARD),
            timeout=300,
        )
        wait_cluster_observed(CLUSTER)

        assert set(list_shards(psmdb_client, config)) == {LEGACY_SHARD}
        assert primary_shards(psmdb_client, config) == dict.fromkeys(
            PINNED_DBS.values(), LEGACY_SHARD
        )
        assert INSTANCES_SHARD not in instances.read_cr(CLUSTER)["status"]["replsets"]

        for document in PINNED_DBS:
            check_through_mongos(psmdb_client, config, test_paths, document)
            check_on_members(
                psmdb_client, config, test_paths, document=document, shard=LEGACY_SHARD
            )
