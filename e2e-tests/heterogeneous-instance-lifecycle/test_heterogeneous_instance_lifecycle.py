#!/usr/bin/env python3

import json
import logging
import os
import re
from collections.abc import Callable

import pytest
import yaml
from lib import instances, members
from lib.config import render_cluster_config
from lib.kubectl import kubectl_bin, wait_cluster_observed, wait_for_delete
from lib.members import Replset
from lib.mongo import MongoManager
from lib.utils import Paths, qualify_image
from lib.writer import ContinuousWriter

logger = logging.getLogger(__name__)

PSMDB = "lifecycle"

# An election takes about 10 seconds. A longer pause than this means writes did not recover
# by themselves.
MAX_WRITE_PAUSE_SECONDS = 120


@pytest.fixture(scope="class", autouse=True)
def namespace(create_infra: Callable[[str], str], test_paths: Paths) -> str:
    """Deploy the operator and the user secrets"""
    name = create_infra("heterogeneous-instance-lifecycle")
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
    return name


@pytest.fixture(scope="class")
def replset(namespace: str, psmdb_client: MongoManager) -> Replset:
    return Replset(psmdb_client, namespace, PSMDB)


@pytest.fixture(scope="class")
def writer(replset: Replset) -> ContinuousWriter:
    return ContinuousWriter(replset)


def released_image(target: str) -> str:
    """A released mongod image of the same MongoDB major version as target.

    The update must not be a major upgrade: that also changes the FCV and is covered by
    mongod-major-upgrade.
    """
    # CI builds are tagged <branch>-mongod8.0, released images 8.0.12-4.
    version = re.search(r"(?:-mongod|/percona-server-mongodb:)(\d+\.\d+)[^:/]*$", target)
    assert version, f"no MongoDB version in {target}"
    registry = os.environ["REGISTRY_NAME"].rstrip("/") + "/"
    return qualify_image(f"percona/percona-server-mongodb:{version.group(1)}", registry)


def pvc_names() -> set[str]:
    out = kubectl_bin("get", "pvc", "-o", "jsonpath={.items[*].metadata.name}")
    return set(out.split())


class TestHeterogeneousInstanceLifecycle:
    """Update, remove, add, scale and rename groups while a client writes with w:majority,
    then delete the cluster"""

    @pytest.mark.dependency()
    def test_create_cluster(
        self, replset: Replset, writer: ContinuousWriter, test_paths: Paths
    ) -> None:
        """Create 3 + 2 voters on a released mongod image and start the writer"""
        target = os.environ["IMAGE_MONGOD"]
        initial = released_image(target)
        assert initial != target, f"the update would be a no-op: both images are {target}"

        cr = yaml.safe_load(
            render_cluster_config(f"{test_paths['test_dir']}/conf/{PSMDB}-rs0.yml")
        )
        cr["spec"]["image"] = initial
        kubectl_bin("apply", "-f", "-", input_data=yaml.dump(cr))
        instances.wait_for_instances_running(PSMDB)

        votes = {pod: member["votes"] for pod, member in replset.config().items()}
        assert votes == dict.fromkeys(replset.data_pods(), 1), votes

        replset.create_app_user()
        writer.start()

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceLifecycle::test_create_cluster"])
    def test_image_change_restarts_every_group(
        self, replset: Replset, writer: ContinuousWriter
    ) -> None:
        """D6: groups restart one after another, never two voters at once, no write is lost"""
        groups = replset.groups()
        voters = replset.data_pods()
        before = members.snapshot(PSMDB)
        term = replset.term()
        first_id = writer.last_id()

        image = os.environ["IMAGE_MONGOD"]
        patch = json.dumps({"spec": {"image": image}})
        kubectl_bin("patch", "psmdb", PSMDB, "--type=merge", "-p", patch)

        seen_down: set[str] = set()

        def updated() -> bool:
            down = members.pods_down(PSMDB, voters)
            assert len(down) <= 1, f"{len(down)} voters are down at the same time: {down}"
            seen_down.update(down)
            current = members.snapshot(PSMDB).pods
            replaced = [p for p in voters if p in current and current[p].uid != before.pods[p].uid]
            logger.info(f"down now: {down}, replaced: {replaced}")
            return not down and len(replaced) == len(voters)

        instances.wait_until("every voter to be replaced", updated, timeout=900, interval=2)
        assert seen_down == set(voters), (
            f"the check for voters that are down never saw {sorted(set(voters) - seen_down)}"
        )

        for pod in voters:
            running = kubectl_bin("get", "pod", pod, "-o", "jsonpath={.spec.containers[0].image}")
            assert running == image, f"{pod} runs {running}, expected {image}"

        created = members.pod_creation_times(PSMDB)
        cold = [created[pod] for pod in groups["cold"].pods]
        mongod = [created[pod] for pod in groups["mongod"].pods]
        assert max(cold) < min(mongod) or max(mongod) < min(cold), (
            f"the two groups were restarted in a mix: {created}"
        )

        wait_cluster_observed(PSMDB)
        replset.wait_primary_in(voters)
        writer.wait_for_writes()
        pause = writer.read().longest_pause(first_id)
        # The plan leaves the accepted number of elections to the developers, so it is only
        # recorded here.
        logger.info(f"elections: {replset.term() - term}, longest write pause: {pause:.1f}s")
        assert pause < MAX_WRITE_PAUSE_SECONDS, f"writes stopped for {pause:.0f}s"
        writer.check_no_write_lost()

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceLifecycle::test_image_change_restarts_every_group"]
    )
    def test_remove_group_with_primary(self, replset: Replset, writer: ContinuousWriter) -> None:
        """C1: remove the group that holds the primary, the members leave one at a time"""
        cold = replset.groups()["cold"]
        assert replset.config()[cold.pods[0]]["priority"] == 1
        instances.set_rs_configs(PSMDB, {"cold": {"votes": 1, "priority": 10}})
        primary = replset.wait_primary_in(cold.pods)
        wait_cluster_observed(PSMDB)

        before = members.snapshot(PSMDB)
        first_id = writer.last_id()
        logger.info(f"removing group cold, which holds the primary {primary}")
        instances.remove_instance(PSMDB, "cold")

        def removed() -> bool:
            leaving = members.pods_leaving(PSMDB, cold.pods)
            present = sorted(set(members.snapshot(PSMDB).pods) & set(cold.pods))
            logger.info(f"cold pods present: {present}, terminating or gone: {leaving}")
            assert not (cold.pods[0] in leaving and cold.pods[1] in present), (
                f"{cold.pods[0]} was deleted before {cold.pods[1]} was gone"
            )
            return not present and cold.statefulset not in instances.statefulset_names(PSMDB)

        instances.wait_until("group cold to be gone", removed, timeout=600, interval=2)
        wait_cluster_observed(PSMDB)

        mongod = replset.groups()["mongod"]
        new_primary = replset.wait_primary_in(mongod.pods)
        logger.info(f"the primary moved from {primary} to {new_primary}")
        replset.wait_members(mongod.pods)
        members.assert_untouched(before, members.snapshot(PSMDB), mongod)
        assert set(cold.pvcs) <= pvc_names(), f"removing the group deleted PVCs of {cold.pvcs}"

        writer.wait_for_writes()
        pause = writer.read().longest_pause(first_id)
        logger.info(f"longest write pause: {pause:.1f}s")
        assert pause < MAX_WRITE_PAUSE_SECONDS, f"writes stopped for {pause:.0f}s"
        writer.check_no_write_lost()

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceLifecycle::test_remove_group_with_primary"]
    )
    def test_add_and_scale_group(self, replset: Replset, writer: ContinuousWriter) -> None:
        """D5: add a group, scale it 1 -> 3 -> 1. The other group is not touched"""
        mongod = replset.groups()["mongod"]
        before = members.snapshot(PSMDB)

        # No vote, so the number of voters stays odd at every size.
        instances.add_instance(
            PSMDB,
            {
                "name": "extra",
                "replicas": 1,
                "rsConfig": {"votes": 0, "priority": 0},
                "volumeSpec": {
                    "persistentVolumeClaim": {"resources": {"requests": {"storage": "1Gi"}}}
                },
            },
        )
        for replicas in (1, 3):
            if replicas > 1:
                instances.scale_instance(PSMDB, "extra", replicas)
            instances.wait_for_instances_running(PSMDB)
            wait_cluster_observed(PSMDB)
            replset.wait_members(replset.data_pods())
            writer.check_no_write_lost()

        full = replset.groups()["extra"]
        extra_uid = members.snapshot(PSMDB).pods[full.pods[0]].uid
        instances.scale_instance(PSMDB, "extra", 1)

        def scaled_down() -> bool:
            present = set(members.snapshot(PSMDB).pods) & set(full.pods)
            logger.info(f"extra pods present: {sorted(present)}")
            return present == {full.pods[0]}

        instances.wait_until("extra to scale down to 1", scaled_down, timeout=300)
        wait_cluster_observed(PSMDB)
        replset.wait_members([*mongod.pods, full.pods[0]])

        after = members.snapshot(PSMDB)
        assert after.pods[full.pods[0]].uid == extra_uid, f"{full.pods[0]} was restarted"
        members.assert_untouched(before, after, mongod)
        assert set(full.pvcs) <= pvc_names(), f"scaling down deleted PVCs of {full.pvcs}"
        writer.wait_for_writes()

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceLifecycle::test_add_and_scale_group"]
    )
    def test_rename_group(self, replset: Replset, writer: ContinuousWriter) -> None:
        """D5: a rename is a new group plus the removal of the old one"""
        mongod, old = replset.groups()["mongod"], replset.groups()["extra"]
        before = members.snapshot(PSMDB)

        instances.set_instance_field(PSMDB, "extra", "/name", "analytics")

        def renamed() -> bool:
            present = instances.statefulset_names(PSMDB)
            logger.info(f"statefulsets: {sorted(present)}")
            return old.statefulset not in present and f"{replset.service}-analytics" in present

        instances.wait_until("analytics to replace extra", renamed, timeout=600)
        instances.wait_for_instances_running(PSMDB)
        wait_cluster_observed(PSMDB)

        replset.wait_members(replset.data_pods())
        assert f"{replset.service}-analytics-0" in replset.data_pods()
        members.assert_untouched(before, members.snapshot(PSMDB), mongod)
        assert set(old.pvcs) <= pvc_names(), f"the rename deleted PVCs of {old.pvcs}"

        replset.wait_primary_in(mongod.pods)
        writer.wait_for_writes()
        writer.check_no_write_lost()

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceLifecycle::test_rename_group"])
    def test_delete_cluster_in_order(self, replset: Replset) -> None:
        """delete-psmdb-pods-in-order: the group that holds the primary is scaled down last"""
        # The operator works through the groups by name. The primary moves to a group that is not
        # the last one by name, and not `mongod`, so only the primary can explain the order.
        instances.add_instance(
            PSMDB,
            {
                "name": "failover",
                "replicas": 2,
                "rsConfig": {"votes": 1, "priority": 10},
                "volumeSpec": {
                    "persistentVolumeClaim": {"resources": {"requests": {"storage": "1Gi"}}}
                },
            },
        )
        instances.wait_for_instances_running(PSMDB)
        wait_cluster_observed(PSMDB)
        groups = replset.groups()
        assert sorted(groups) == ["analytics", "failover", "mongod"]
        replset.wait_members(replset.data_pods())
        failover = groups["failover"]
        primary = replset.wait_primary_in(failover.pods, timeout=300)
        finalizers = instances.read_cr(PSMDB)["metadata"].get("finalizers", [])
        assert finalizers == ["percona.com/delete-psmdb-pods-in-order"], finalizers

        with instances.recorded_replicas(PSMDB) as recorded:
            logger.info(f"deleting the cluster, the primary is {primary}")
            kubectl_bin("delete", "psmdb", PSMDB, "--wait=false")
            wait_for_delete(f"psmdb/{PSMDB}", timeout=600)
            # The finalizer holds the CR until every pod is gone. Pods left here mean that the
            # garbage collector removes them, in no order.
            left = sorted(members.snapshot(PSMDB).pods)
            sizes = recorded()

        logger.info(f"statefulset sizes as (position, replicas): {sizes}")
        assert not left, f"the CR was deleted before its pods: {left}"
        for group in groups.values():
            steps = [replicas for _, replicas in sizes[group.statefulset]]
            assert steps == list(range(len(group.pods), -1, -1)), (
                f"{group.statefulset} was not scaled down one member at a time: {steps}"
            )

        # [0] is the size before the delete, [1] the first step down, [-1] the step to 0.
        primary_starts = sizes[failover.statefulset][1][0]
        for name in ("analytics", "mongod"):
            stopped = sizes[groups[name].statefulset][-1][0]
            assert stopped < primary_starts, (
                f"{failover.statefulset} holds the primary and was scaled down before {name} "
                f"was at 0: {sizes}"
            )

        # Without percona.com/delete-psmdb-pvc the data stays.
        pvcs = {pvc for group in groups.values() for pvc in group.pvcs}
        assert pvcs <= pvc_names(), f"the delete removed PVCs: {sorted(pvcs - pvc_names())}"
