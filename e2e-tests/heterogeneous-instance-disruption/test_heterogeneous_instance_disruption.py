#!/usr/bin/env python3

import logging
from collections.abc import Callable

import pytest
from lib import instances, members
from lib.config import apply_cluster
from lib.disruption import cordoned_nodes, evict_pod, pdb_status
from lib.kubectl import kubectl_bin
from lib.members import Replset
from lib.mongo import MongoManager
from lib.utils import Paths

logger = logging.getLogger(__name__)

DEFAULT_PDB = "default-pdb"
MIN_AVAILABLE = "min-available"


@pytest.fixture(scope="class", autouse=True)
def namespace(create_infra: Callable[[str], str], test_paths: Paths) -> str:
    """Deploy the operator and the user secrets"""
    name = create_infra("heterogeneous-instance-disruption")
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
    return name


@pytest.fixture(scope="class")
def replsets(namespace: str, psmdb_client: MongoManager) -> dict[str, Replset]:
    return {name: Replset(psmdb_client, namespace, name) for name in (DEFAULT_PDB, MIN_AVAILABLE)}


def wait_pdb(rs: Replset, healthy: int, allowed: int) -> None:
    """Wait until the budget of the replica set counts `healthy` pods and allows `allowed`"""

    def settled() -> bool:
        status = pdb_status(rs.service)
        logger.info(f"pdb {rs.service}: {status}")
        return (status.get("currentHealthy"), status.get("disruptionsAllowed", 0)) == (
            healthy,
            allowed,
        )

    what = f"pdb {rs.service} to have {healthy} healthy pods and allow {allowed} disruptions"
    instances.wait_until(what, settled, timeout=180)


def check_second_eviction_is_refused(rs: Replset, budget_pods: int) -> None:
    """Evict two data-bearing voters while evicted pods cannot start again.

    budget_pods is the number of pods the budget has to count: the voters.
    """
    mongod = rs.groups()["mongod"]
    primary = rs.wait_primary_in(mongod.pods)
    first, second = [pod for pod in mongod.pods if pod != primary]
    before = members.snapshot(rs.psmdb)
    wait_pdb(rs, healthy=budget_pods, allowed=1)

    with cordoned_nodes():
        refusal = evict_pod(first, rs.namespace)
        assert not refusal, f"the first eviction was refused: {refusal}"
        members.wait_unschedulable(rs.psmdb, first, before.pods[first].uid)
        wait_pdb(rs, healthy=budget_pods - 1, allowed=0)

        assert evict_pod(second, rs.namespace), (
            f"the budget let {second} go while {first} is down: writes lose their majority"
        )
        assert members.pods_down(rs.psmdb, rs.data_pods()) == [first]
        assert members.snapshot(rs.psmdb).pods[second] == before.pods[second]

        rs.insert(2)
        rs.check_ids([1, 2], [pod for pod in rs.data_pods() if pod != first])

    instances.wait_for_instances_running(rs.psmdb)
    rs.check_ids([1, 2], rs.data_pods())


class TestHeterogeneousInstanceDisruption:
    """The PodDisruptionBudget keeps enough data-bearing voters for w:majority writes"""

    @pytest.mark.dependency()
    def test_create_clusters(self, replsets: dict[str, Replset], test_paths: Paths) -> None:
        """Create both clusters side by side and write a document to each"""
        for name in replsets:
            apply_cluster(f"{test_paths['test_dir']}/conf/{name}-rs0.yml")
        for name, rs in replsets.items():
            instances.wait_for_instances_running(name)
            rs.create_app_user()
            rs.insert(1)
            rs.check_ids([1], rs.data_pods())

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceDisruption::test_create_clusters"])
    def test_default_budget_does_not_count_on_the_arbiter(
        self, replsets: dict[str, Replset]
    ) -> None:
        """C4: 5 voters, one of them an arbiter. A second eviction would stop w:majority writes"""
        rs = replsets[DEFAULT_PDB]
        voters = [pod for pod, member in rs.config().items() if member["votes"] == 1]
        assert len(voters) == 5, f"expected 5 voters, got {voters}"
        check_second_eviction_is_refused(rs, budget_pods=5)

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceDisruption::test_create_clusters"])
    def test_min_available_does_not_count_non_voting_pods(
        self, replsets: dict[str, Replset]
    ) -> None:
        """C5: minAvailable 2 with 3 voters and 3 non-voting members means 2 voters"""
        rs = replsets[MIN_AVAILABLE]
        voters = [pod for pod, member in rs.config().items() if member["votes"] == 1]
        assert sorted(voters) == rs.groups()["mongod"].pods
        check_second_eviction_is_refused(rs, budget_pods=3)
