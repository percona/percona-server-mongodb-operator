"""Checks on the members of one replica set: pod restarts, primary, data per member.

Every read that says something about one member uses a direct connection to that member.
"""

import json
import logging
from collections.abc import Collection, Iterable
from dataclasses import dataclass
from functools import partial
from typing import Any

from . import instances
from .instances import InstanceGroup
from .kubectl import kubectl_bin
from .mongo import MongoManager
from .utils import retry

logger = logging.getLogger(__name__)

# System users from e2e-tests/conf/secrets.yml and the application user the tests create.
_USERS = {
    "app": "myApp:myPass",
    "clusterAdmin": "clusterAdmin:clusterAdmin123456",
    "userAdmin": "userAdmin:userAdmin123456",
}


@dataclass(frozen=True)
class PodState:
    """What changes when a pod is replaced, or when a container in it restarts."""

    uid: str
    revision: str
    restarts: tuple[tuple[str, int], ...]


@dataclass(frozen=True)
class Snapshot:
    """Pods and StatefulSets of a replica set at one moment."""

    pods: dict[str, PodState]
    statefulsets: dict[str, tuple[str, str, str]]  # uid, currentRevision, updateRevision


def _items(kind: str, cluster: str, rs: str) -> list[dict[str, Any]]:
    selector = f"{instances.LABEL_INSTANCE}={cluster},{instances.LABEL_REPLSET}={rs}"
    out = kubectl_bin("get", kind, "-l", selector, "-o", "json")
    items: list[dict[str, Any]] = json.loads(out)["items"]
    return items


def snapshot(cluster: str, rs: str = "rs0") -> Snapshot:
    pods = {
        pod["metadata"]["name"]: PodState(
            uid=pod["metadata"]["uid"],
            revision=pod["metadata"]["labels"].get("controller-revision-hash", ""),
            restarts=tuple(
                sorted(
                    (status["name"], status["restartCount"])
                    for status in pod["status"].get("containerStatuses", [])
                )
            ),
        )
        for pod in _items("pods", cluster, rs)
    }
    statefulsets = {
        sts["metadata"]["name"]: (
            sts["metadata"]["uid"],
            sts["status"].get("currentRevision", ""),
            sts["status"].get("updateRevision", ""),
        )
        for sts in _items("sts", cluster, rs)
    }
    return Snapshot(pods, statefulsets)


def assert_untouched(before: Snapshot, after: Snapshot, group: InstanceGroup) -> None:
    """Assert that no pod of the group restarted and its StatefulSet has no new revision."""
    for pod in group.pods:
        assert pod in before.pods, f"{pod} is missing from the first snapshot"
        assert after.pods.get(pod) == before.pods[pod], (
            f"{pod} was restarted: {before.pods[pod]} -> {after.pods.get(pod)}"
        )
    sts = group.statefulset
    assert after.statefulsets.get(sts) == before.statefulsets[sts], (
        f"statefulset {sts} changed (uid, currentRevision, updateRevision): "
        f"{before.statefulsets[sts]} -> {after.statefulsets.get(sts)}"
    )


def _condition(pod: dict[str, Any], name: str) -> dict[str, Any]:
    for condition in pod["status"].get("conditions", []):
        if condition["type"] == name:
            return dict(condition)
    return {}


def pods_down(cluster: str, expected: Iterable[str], rs: str = "rs0") -> list[str]:
    """The expected pods that are missing, terminating or not ready right now."""
    up = {
        pod["metadata"]["name"]
        for pod in _items("pods", cluster, rs)
        if "deletionTimestamp" not in pod["metadata"]
        and _condition(pod, "Ready").get("status") == "True"
    }
    return sorted(set(expected) - up)


def pods_leaving(cluster: str, expected: Iterable[str], rs: str = "rs0") -> list[str]:
    """The expected pods that are deleted or terminating. A pod that is only not ready stays."""
    staying = {
        pod["metadata"]["name"]
        for pod in _items("pods", cluster, rs)
        if "deletionTimestamp" not in pod["metadata"]
    }
    return sorted(set(expected) - staying)


def pod_creation_times(cluster: str, rs: str = "rs0") -> dict[str, str]:
    """creationTimestamp by pod. RFC 3339 in UTC, so the strings compare as times."""
    return {
        pod["metadata"]["name"]: pod["metadata"]["creationTimestamp"]
        for pod in _items("pods", cluster, rs)
    }


def wait_unschedulable(
    cluster: str, pod: str, old_uid: str, rs: str = "rs0", timeout: int = 180
) -> None:
    """Wait until the pod was replaced and no node takes the new one."""

    def unschedulable() -> bool:
        current = next(
            (p for p in _items("pods", cluster, rs) if p["metadata"]["name"] == pod), None
        )
        if current is None or current["metadata"]["uid"] == old_uid:
            return False
        scheduled = _condition(current, "PodScheduled")
        logger.info(f"{pod}: phase={current['status'].get('phase')} PodScheduled={scheduled}")
        return scheduled.get("reason") == "Unschedulable"

    instances.wait_until(f"the new {pod} to be unschedulable", unschedulable, timeout=timeout)


@dataclass(frozen=True)
class Replset:
    """A replica set built from instances[] and the client pod that talks to it."""

    client: MongoManager
    namespace: str
    psmdb: str
    rs: str = "rs0"

    @property
    def service(self) -> str:
        return f"{self.psmdb}-{self.rs}"

    def uri(self, user: str = "app") -> str:
        return f"{_USERS[user]}@{self.service}.{self.namespace}"

    def groups(self) -> dict[str, InstanceGroup]:
        return {g.name: g for g in instances.read_instance_groups(self.psmdb, self.rs)}

    def data_pods(self) -> list[str]:
        return [pod for g in self.groups().values() if g.data_bearing for pod in g.pods]

    def run(self, command: str, user: str = "app") -> str:
        """Run a command through the replica set connection, so on the primary."""
        return self.client.run_mongosh(command, self.uri(user), timeout=60).strip()

    def run_on(self, pod: str, command: str, user: str = "app") -> str:
        """Run a command on one member."""
        uri = f"{_USERS[user]}@{pod}.{self.service}.{self.namespace}"
        return self.client.run_mongosh(command, uri, direct=True).strip()

    def config(self) -> dict[str, dict[str, Any]]:
        """rs.conf().members by pod name."""
        return instances.member_config(
            self.run("EJSON.stringify(rs.conf().members)", "clusterAdmin")
        )

    def term(self) -> int:
        """The election term. Every election raises it by at least one."""
        return int(self.run("Number(rs.status().term)", "clusterAdmin"))

    def writable_pods(self, pods: Iterable[str]) -> list[str]:
        """The pods that call themselves the writable primary."""
        command = "db.hello().isWritablePrimary"
        return [pod for pod in pods if self.run_on(pod, command, "clusterAdmin") == "true"]

    def wait_primary_in(self, pods: Collection[str], timeout: int = 180) -> str:
        """Wait until exactly one data member is the writable primary, and it is one of pods."""
        found: list[str] = []

        def elected() -> bool:
            found[:] = self.writable_pods(self.data_pods())
            logger.info(f"writable primary: {found}")
            return len(found) == 1 and found[0] in pods

        instances.wait_until(f"a single primary among {sorted(pods)}", elected, timeout=timeout)
        return found[0]

    def wait_members(self, pods: Collection[str], timeout: int = 180) -> None:
        """Wait until rs.conf() lists exactly these pods.

        The operator can report the cluster ready before it drops a removed member.
        """

        def matches() -> bool:
            members = sorted(self.config())
            logger.info(f"rs.conf() members: {members}")
            return members == sorted(pods)

        instances.wait_until(f"rs.conf() to list {sorted(pods)}", matches, timeout=timeout)

    def create_app_user(self) -> None:
        self.run(
            'db.createUser({user:"myApp",pwd:"myPass",roles:[{db:"myApp",role:"readWrite"}]})',
            "userAdmin",
        )

    def insert(self, doc_id: int) -> None:
        """Insert a document and wait until a majority of the voters has it."""
        concern = "{ writeConcern: { w: 'majority', wtimeout: 30000 } }"
        out = self.run(
            f"db.getSiblingDB('myApp').test.insertOne({{ _id: {doc_id} }}, {concern}).acknowledged"
        )
        assert out == "true", f"{self.service}: w:majority write was not acknowledged: {out}"

    def ids_on(self, pod: str, collection: str = "test") -> set[int]:
        """The _id of every document this member holds."""
        coll = f"db.getSiblingDB('myApp').getCollection('{collection}')"
        out = self.run_on(
            pod, f"EJSON.stringify({coll}.find({{}}, {{ _id: 1 }}).toArray().map((d) => d._id))"
        )
        return set(json.loads(out))

    def check_ids(
        self, expected: Collection[int], pods: Iterable[str], collection: str = "test"
    ) -> None:
        """Assert each of the pods holds every expected document. Retried for replication lag."""
        assert expected, "no documents to look for"

        def check(pod: str) -> None:
            missing = sorted(set(expected) - self.ids_on(pod, collection))
            assert not missing, (
                f"{pod} misses {len(missing)} of {len(expected)} documents in {collection}, "
                f"first ones: {missing[:10]}"
            )

        for pod in pods:
            retry(partial(check, pod), max_attempts=12, delay=5)
            logger.info(f"{pod} holds all {len(expected)} documents of {collection}")
