#!/usr/bin/env python3

import logging
import time
from collections.abc import Callable

import pytest
from lib import instances, members, operator_log
from lib.config import apply_cluster
from lib.kubectl import (
    kubectl_bin,
    sts_generation,
    wait_cluster_observed,
    wait_for_sts_rollout,
)
from lib.members import Replset
from lib.mongo import MongoManager
from lib.utils import Paths

logger = logging.getLogger(__name__)

ONE_VOTER = "one-voter"
LAST_MEMBER = "last-member"
ARBITER_DOWN = "arbiter-down"

WAITING_FOR_VOTERS = "waiting for unavailable voting members of this replica set"

# The operator reconciles every 5 seconds, so a blocked update is retried about ten times.
BLOCKED_SECONDS = 60


@pytest.fixture(scope="class", autouse=True)
def namespace(create_infra: Callable[[str], str], test_paths: Paths) -> str:
    """Deploy the operator and the user secrets"""
    name = create_infra("heterogeneous-instance-quorum")
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
    return name


@pytest.fixture(scope="class")
def replsets(namespace: str, psmdb_client: MongoManager) -> dict[str, Replset]:
    return {
        name: Replset(psmdb_client, namespace, name)
        for name in (ONE_VOTER, LAST_MEMBER, ARBITER_DOWN)
    }


def assert_arbiter_down(rs: Replset) -> None:
    arbiter = rs.groups()["arbiter"].pods
    assert members.pods_down(rs.psmdb, arbiter) == arbiter, "the arbiter is running again"


class TestHeterogeneousInstanceQuorum:
    """Small replica sets where one member more or less decides about the majority"""

    @pytest.mark.dependency()
    def test_create_clusters(self, replsets: dict[str, Replset], test_paths: Paths) -> None:
        """Create the three clusters side by side and write a document to each"""
        for name in replsets:
            apply_cluster(f"{test_paths['test_dir']}/conf/{name}-rs0.yml")
        for name, rs in replsets.items():
            instances.wait_for_instances_running(name)
            rs.create_app_user()
            rs.insert(1)
            rs.check_ids([1], rs.data_pods())

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceQuorum::test_create_clusters"])
    def test_single_voter_is_stepped_down_by_force(self, replsets: dict[str, Replset]) -> None:
        """C7: with one electable member and a hidden one, the step-down is forced"""
        rs = replsets[ONE_VOTER]
        mongod, hidden = rs.groups()["mongod"], rs.groups()["hidden"]
        electable = [pod for pod, member in rs.config().items() if member["priority"] > 0]
        assert electable == mongod.pods

        before = members.snapshot(ONE_VOTER)
        generation = sts_generation(mongod.statefulset)
        position = operator_log.log_position()
        instances.set_replset_annotations(ONE_VOTER, {"e2e-update": "1"})
        wait_for_sts_rollout(mongod.statefulset, generation + 1)
        wait_cluster_observed(ONE_VOTER)

        after = members.snapshot(ONE_VOTER)
        assert after.pods[mongod.pods[0]].uid != before.pods[mongod.pods[0]].uid
        members.assert_untouched(before, after, hidden)

        log = operator_log.lines_since(position, ONE_VOTER)
        step_downs = [line for line in log if "doing step down..." in line.text]
        assert step_downs, "the operator did not log a step-down"
        assert all(line.fields.get("force") is True for line in step_downs), step_downs
        failed = [
            line.text for line in log if "failed to do" in line.text and "step down" in line.text
        ]
        assert not failed, failed

        rs.wait_primary_in(mongod.pods)
        rs.insert(2)
        rs.check_ids([1, 2], rs.data_pods())

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceQuorum::test_create_clusters"])
    def test_remove_primary_group_down_to_one_member(self, replsets: dict[str, Replset]) -> None:
        """C1, the CR from the review: the removed group holds the primary and 2 of 3 votes"""
        rs = replsets[LAST_MEMBER]
        mongod, cold = rs.groups()["mongod"], rs.groups()["cold"]
        primary = rs.wait_primary_in(cold.pods)
        before = members.snapshot(LAST_MEMBER)

        logger.info(f"removing group cold, which holds the primary {primary}")
        instances.remove_instance(LAST_MEMBER, "cold")

        def removed() -> bool:
            present = sorted(set(members.snapshot(LAST_MEMBER).pods) & set(cold.pods))
            logger.info(f"cold pods present: {present}")
            return not present and cold.statefulset not in instances.statefulset_names(LAST_MEMBER)

        instances.wait_until("group cold to be gone", removed, timeout=600)

        # One vote of three is left until the operator drops the removed members from the
        # config. The replica set must not stay read-only.
        rs.wait_primary_in(mongod.pods, timeout=300)
        wait_cluster_observed(LAST_MEMBER)
        rs.wait_members(mongod.pods)
        members.assert_untouched(before, members.snapshot(LAST_MEMBER), mongod)
        rs.insert(2)
        rs.check_ids([1, 2], mongod.pods)

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceQuorum::test_create_clusters"])
    def test_update_waits_for_arbiter_with_two_mongods(self, replsets: dict[str, Replset]) -> None:
        """C3: 2 mongods and the arbiter down, one restart would stop writes"""
        rs = replsets[ARBITER_DOWN]
        mongod, arbiter = rs.groups()["mongod"], rs.groups()["arbiter"]
        arbiter_uid = members.snapshot(ARBITER_DOWN).pods[arbiter.pods[0]].uid

        instances.set_instance_field(
            ARBITER_DOWN, "arbiter", "/nodeSelector", {"e2e.percona.com/no-such-node": "true"}
        )
        members.wait_unschedulable(ARBITER_DOWN, arbiter.pods[0], arbiter_uid)
        instances.wait_spec_observed(ARBITER_DOWN)

        before = members.snapshot(ARBITER_DOWN)
        position = operator_log.log_position()
        instances.set_replset_annotations(ARBITER_DOWN, {"e2e-update": "1"})

        def blocked() -> bool:
            return any(
                WAITING_FOR_VOTERS in line.text
                and line.fields.get("statefulset") == mongod.statefulset
                and line.fields.get("unavailable") == arbiter.pods
                for line in operator_log.lines_since(position, ARBITER_DOWN)
            )

        instances.wait_until(f"the log to name {arbiter.pods[0]} as unavailable", blocked)
        instances.wait_spec_observed(ARBITER_DOWN)

        # A new revision is waiting, so an unchanged pod means that the update is held back.
        _, _, new_revision = members.snapshot(ARBITER_DOWN).statefulsets[mongod.statefulset]
        assert new_revision != before.statefulsets[mongod.statefulset][2]
        deadline = time.monotonic() + BLOCKED_SECONDS
        while time.monotonic() < deadline:
            current = members.snapshot(ARBITER_DOWN).pods
            for pod in mongod.pods:
                assert current.get(pod) == before.pods[pod], f"{pod} was restarted"
            time.sleep(5)

        assert_arbiter_down(rs)
        rs.insert(2)
        rs.check_ids([1, 2], mongod.pods)

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceQuorum::test_update_waits_for_arbiter_with_two_mongods"]
    )
    def test_update_continues_without_arbiter_with_four_mongods(
        self, replsets: dict[str, Replset]
    ) -> None:
        """C2: 4 mongods and the arbiter down, 3 of 5 votes stay during a restart"""
        rs = replsets[ARBITER_DOWN]
        sts = rs.groups()["mongod"].statefulset
        held_back = members.snapshot(ARBITER_DOWN)

        # With two more voters the update from the previous step may go on.
        generation = sts_generation(sts)
        old_pods = rs.groups()["mongod"].pods
        instances.scale_instance(ARBITER_DOWN, "mongod", 4)
        wait_for_sts_rollout(sts, generation + 1, timeout=900)
        mongod = rs.groups()["mongod"]
        current = members.snapshot(ARBITER_DOWN).pods
        for pod in old_pods:
            assert current[pod].uid != held_back.pods[pod].uid, f"{pod} was not updated"

        def all_vote() -> bool:
            votes = {pod: member["votes"] for pod, member in rs.config().items()}
            logger.info(f"votes: {votes}")
            return all(votes.get(pod) == 1 for pod in mongod.pods)

        instances.wait_until("4 mongods to vote", all_vote, timeout=300)
        rs.check_ids([1, 2], mongod.pods)
        assert_arbiter_down(rs)

        # The case from the review: a healthy set of 4, only the arbiter is down.
        before = members.snapshot(ARBITER_DOWN)
        generation = sts_generation(sts)
        position = operator_log.log_position()
        instances.set_replset_annotations(ARBITER_DOWN, {"e2e-update": "2"})
        wait_for_sts_rollout(sts, generation + 1, timeout=900)
        instances.wait_spec_observed(ARBITER_DOWN)

        after = members.snapshot(ARBITER_DOWN).pods
        for pod in mongod.pods:
            assert after[pod].uid != before.pods[pod].uid, f"{pod} was not updated"
        waiting = [
            line.text
            for line in operator_log.lines_since(position, ARBITER_DOWN)
            if WAITING_FOR_VOTERS in line.text
        ]
        assert not waiting, f"the update waited for the arbiter: {waiting[0]}"

        assert_arbiter_down(rs)
        rs.wait_primary_in(mongod.pods)
        rs.insert(3)
        rs.check_ids([1, 2, 3], mongod.pods)
