"""Helpers to convert a replica set to instances[] and to prove that a cluster did not change.

The conversion of a legacy replica set with the reserved names (mongod, nonVoting, arbiter,
hidden) promises to change nothing. An unchanged cluster also looks healthy when the operator
never saw the new spec, so every check here compares a snapshot from before the change with the
cluster after the operator has reconciled it.
"""

import copy
import json
import logging
import time
from typing import Any, NamedTuple

import yaml

from .allure_support import step
from .instances import LABEL_INSTANCE, LABEL_REPLSET, member_config, read_cr
from .kubectl import kubectl_bin, wait_cluster_observed
from .mongo import MongoManager, member_uri, service_uri
from .utils import render_yaml_diff, retry

logger = logging.getLogger(__name__)

RS = "rs0"

# legacy block of a replica set -> the reserved instance name that replaces it
_SIDE_ROLES = {"arbiter": "arbiter", "nonvoting": "nonVoting", "hidden": "hidden"}

# Everything the operator creates for a replica set, except the PodDisruptionBudgets.
WORKLOAD_KINDS = ("pods", "statefulsets", "persistentvolumeclaims", "services", "configmaps")
ALL_KINDS = (*WORKLOAD_KINDS, "poddisruptionbudgets")

# The operator reconciles every 5s. A template change shows up in the first reconcile, but votes
# change one per reconcile, so the cluster is watched for about ten of them.
SOAK_SECONDS = 60


class Member(NamedTuple):
    """The replica set member fields that the role of a pod decides."""

    votes: int
    priority: int
    hidden: bool = False
    arbiter_only: bool = False


def members_with_side_roles(cluster: str, mongods: int) -> dict[str, Member]:
    """Expected members of an even number of mongods, an arbiter, a non-voting and a hidden pod.

    The hidden member could vote too, but then the number of voters would be even, so the
    operator takes its vote away (setVotes in pkg/psmdb/mongo/mongo.go).
    """
    assert mongods % 2 == 0, "the hidden member keeps its vote with an odd number of mongods"
    sts = f"{cluster}-{RS}"
    return {
        **mongod_members(cluster, mongods),
        f"{sts}-arbiter-0": Member(votes=1, priority=0, arbiter_only=True),
        f"{sts}-nv-0": Member(votes=0, priority=0),
        f"{sts}-hidden-0": Member(votes=0, priority=0, hidden=True),
    }


def mongod_members(cluster: str, mongods: int) -> dict[str, Member]:
    return {f"{cluster}-{RS}-{i}": Member(votes=1, priority=2) for i in range(mongods)}


def to_instances(cr: dict[str, Any]) -> dict[str, Any]:
    """Rewrite every replica set of a legacy CR as instances[], the way a user does.

    Only what the CRD forbids next to instances[] moves: size, volumeSpec and the arbiter,
    nonvoting and hidden blocks. The other replica set settings stay where they are, and no
    instance gets an rsConfig.
    """
    converted = copy.deepcopy(cr)
    for replset in converted["spec"]["replsets"]:
        instances = [
            {
                "name": "mongod",
                "replicas": replset.pop("size"),
                "volumeSpec": replset.pop("volumeSpec"),
            }
        ]
        for block, name in _SIDE_ROLES.items():
            role = replset.pop(block, {})
            if role.pop("enabled", False):
                instances.append({"name": name, "replicas": role.pop("size"), **role})
        replset["instances"] = instances
    return converted


def apply_cr(cr: dict[str, Any]) -> None:
    """Apply the whole CR, so that fields removed from it are removed from the cluster too."""
    kubectl_bin("apply", "-f", "-", input_data=yaml.dump(cr))


def assert_format(cluster: str, instances: list[str]) -> None:
    """Check in the live CR that rs0 declares exactly these instances; [] means the old format."""
    replset = next(rs for rs in read_cr(cluster)["spec"]["replsets"] if rs["name"] == RS)
    declared = sorted(instance["name"] for instance in replset.get("instances", []))
    assert declared == sorted(instances), f"{cluster} declares instances {declared}"
    assert ("size" in replset) == (not instances), f"{cluster}: size and instances[]: {replset}"


def snapshot(cluster: str, kinds: tuple[str, ...] = ALL_KINDS) -> dict[str, dict[str, Any]]:
    """Read what changes when an object of the replica set is replaced, restarted or updated."""
    out = kubectl_bin(
        "get",
        ",".join(kinds),
        "-l",
        f"{LABEL_INSTANCE}={cluster},{LABEL_REPLSET}={RS}",
        "-o",
        "json",
    )
    objects = {
        f"{item['kind']}/{item['metadata']['name']}": _identity(item)
        for item in json.loads(out)["items"]
    }
    assert any(name.startswith("Pod/") for name in objects), f"{cluster} has no pods: {objects}"
    return objects


def _identity(item: dict[str, Any]) -> dict[str, Any]:
    identity: dict[str, Any] = {"uid": item["metadata"]["uid"]}
    status = item.get("status", {})
    match item["kind"]:
        case "Pod":
            identity["restarts"] = {
                container["name"]: container["restartCount"]
                for key in ("initContainerStatuses", "containerStatuses")
                for container in status.get(key, [])
            }
        case "StatefulSet":
            identity["generation"] = item["metadata"]["generation"]
            identity["currentRevision"] = status.get("currentRevision")
            identity["updateRevision"] = status.get("updateRevision")
        case "ConfigMap":
            identity["data"] = item.get("data")
        case "PodDisruptionBudget":
            identity["spec"] = item["spec"]
    return identity


@step("Check that nothing changes for {seconds}s")
def assert_unchanged(
    before: dict[str, dict[str, dict[str, Any]]],
    kinds: tuple[str, ...] = ALL_KINDS,
    seconds: int = SOAK_SECONDS,
) -> None:
    """Compare every cluster with its snapshot until the soak ends, and stop at a difference."""
    logger.info(f"Checking for {seconds}s that nothing changes in {sorted(before)}")
    deadline = time.monotonic() + seconds
    while True:
        diffs = [
            render_yaml_diff(objects, snapshot(cluster, kinds), "before", f"{cluster} after")
            for cluster, objects in before.items()
        ]
        assert not any(diffs), "\n".join(filter(None, diffs))
        if time.monotonic() >= deadline:
            return
        time.sleep(10)


def read_rs_conf(client: MongoManager, cluster: str, namespace: str) -> dict[str, Any]:
    """rs.conf() without the term, which changes with an election and not with a reconfiguration.

    The version stays: the operator increases it with every configuration it writes.
    """
    out = client.run_mongosh(
        "EJSON.stringify(rs.conf())",
        service_uri(f"{cluster}-{RS}", namespace, "clusterAdmin", "clusterAdmin123456"),
    )
    conf: dict[str, Any] = json.loads(out)
    conf.pop("term", None)
    return conf


@step("Wait for the members of {cluster} to get their votes")
def wait_members(
    client: MongoManager, cluster: str, namespace: str, expected: dict[str, Member]
) -> None:
    """Wait until rs.conf() has exactly these members. Votes settle one per reconcile."""

    def _check() -> None:
        conf = read_rs_conf(client, cluster, namespace)
        actual = {
            pod: Member(
                votes=member["votes"],
                priority=member["priority"],
                hidden=member["hidden"],
                arbiter_only=member["arbiterOnly"],
            )
            for pod, member in member_config(json.dumps(conf["members"])).items()
        }
        assert actual == expected, f"members of {cluster}: {actual}, expected {expected}"

    retry(_check, max_attempts=30, delay=10)


def create_app_user(client: MongoManager, cluster: str, namespace: str) -> None:
    client.run_mongosh(
        'db.createUser({user:"myApp",pwd:"myPass",roles:[{db:"myApp",role:"readWrite"}]})',
        service_uri(f"{cluster}-{RS}", namespace, "userAdmin", "userAdmin123456"),
    )


@step("Write document {count} to {cluster} and read it from every data member")
def write_and_read_everywhere(
    client: MongoManager,
    cluster: str,
    namespace: str,
    members: dict[str, Member],
    test_dir: str,
    count: int,
) -> None:
    """Insert document number `count` and read all documents so far from every data member.

    Each read is a direct connection, so it is served by that member. compare/find-<count>.json
    has the documents written before the change and the new one.
    """
    replset = f"{cluster}-{RS}"
    client.run_mongosh(
        f"db.getSiblingDB('myApp').test.insertOne({{ x: {100500 + count - 1} }}, "
        "{ writeConcern: { w: 'majority', wtimeout: 30000 } })",
        service_uri(replset, namespace),
    )
    for pod, member in members.items():
        if member.arbiter_only:
            continue
        client.compare_mongo_cmd(
            "find({}, { _id: 0 }).sort({ x: 1 }).toArray()",
            member_uri(replset, pod.removeprefix(f"{replset}-"), namespace),
            test_file=f"{test_dir}/compare/find-{count}.json",
            retries=6,
            direct=True,
        )


@step("Apply a new CR format and check that nothing changes")
def apply_without_change(
    client: MongoManager, namespace: str, crs: list[dict[str, Any]], instances: list[str]
) -> None:
    """Apply CRs that only change the format of rs0 and check that the clusters stay as they are.

    `instances` are the names rs0 must declare in the live CR afterwards, [] for the old format.
    """
    clusters = [cr["metadata"]["name"] for cr in crs]
    objects = {cluster: snapshot(cluster) for cluster in clusters}
    confs = {cluster: read_rs_conf(client, cluster, namespace) for cluster in clusters}
    generations = {cluster: read_cr(cluster)["metadata"]["generation"] for cluster in clusters}

    for cr in crs:
        apply_cr(cr)
    for cluster in clusters:
        assert_format(cluster, instances)
        generation = read_cr(cluster)["metadata"]["generation"]
        assert generation > generations[cluster], f"{cluster}: the apply did not change the CR"
        wait_cluster_observed(cluster, timeout=300)

    assert_unchanged(objects)
    for cluster in clusters:
        wait_cluster_observed(cluster, timeout=60)
        diff = render_yaml_diff(
            confs[cluster],
            read_rs_conf(client, cluster, namespace),
            "before",
            f"rs.conf() of {cluster}",
        )
        assert not diff, diff
