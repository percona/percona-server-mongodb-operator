#!/usr/bin/env python3

import copy
import json
import logging
import os
from collections.abc import Callable
from dataclasses import dataclass
from functools import partial
from typing import Any

import pytest
import yaml
from lib.config import render_cluster_config
from lib.instances import read_cr, wait_until
from lib.kubectl import (
    kubectl_bin,
    sts_generation,
    wait_cluster_observed,
    wait_for_running,
    wait_for_sts_rollout,
)
from lib.mongo import MongoManager
from lib.operator import get_operator_image, released_operator_image, upgrade_operator
from lib.topology_change import (
    WORKLOAD_KINDS,
    Member,
    apply_cr,
    apply_without_change,
    assert_format,
    assert_unchanged,
    create_app_user,
    members_with_side_roles,
    mongod_members,
    read_rs_conf,
    snapshot,
    to_instances,
    wait_members,
    write_and_read_everywhere,
)
from lib.utils import Paths, get_cr_version, render_yaml_diff

logger = logging.getLogger(__name__)

# The last release without instances[]. It stays fixed when newer versions are released.
OLD_VERSION = "1.24.0"

# cluster -> number of mongod pods. "roles" also has an arbiter, a non-voting and a hidden member.
MONGODS = {"three": 3, "five": 5, "roles": 4}
ROLES = "roles"
ROLES_STATEFULSETS = [f"{ROLES}-rs0{suffix}" for suffix in ("", "-arbiter", "-nv", "-hidden")]

# The default PodDisruptionBudget of rs0 after the operator upgrade, still with the old crVersion:
# cluster -> (maxUnavailable, pods it covers). Non-voting pods are not covered.
#
# OPEN QUESTION for the developers: 1.24.0 sets maxUnavailable 1 for the 5 mongod pods, the new
# operator sets 2, and the operator upgrade alone changes it. If that is not intended, change
# the "five" entry here.
DEFAULT_PDB = {"three": (1, 3), "five": (2, 5), ROLES: (1, 6)}


@dataclass(frozen=True)
class UpgradeConfig:
    namespace: str

    def members(self, cluster: str) -> dict[str, Member]:
        if cluster == ROLES:
            return members_with_side_roles(cluster, MONGODS[cluster])
        return mongod_members(cluster, MONGODS[cluster])


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[..., str]) -> UpgradeConfig:
    """Configuration for tests"""
    return UpgradeConfig(
        namespace=create_infra("upgrade-replset-roles", operator_version=OLD_VERSION)
    )


@pytest.fixture(scope="class", autouse=True)
def setup_tests(test_paths: Paths, config: UpgradeConfig) -> None:
    """Setup test environment"""
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")


@pytest.fixture(scope="class")
def crs(test_paths: Paths, config: UpgradeConfig) -> dict[str, dict[str, Any]]:
    """The clusters in the old CR format with crVersion 1.24.0, by name."""
    return {
        cluster: yaml.safe_load(
            render_cluster_config(f"{test_paths['test_dir']}/conf/{cluster}.yml")
        )
        for cluster in MONGODS
    }


def read_pdbs(cluster: str) -> dict[str, dict[str, Any]]:
    """The PodDisruptionBudgets of a cluster, by name."""
    out = kubectl_bin("get", "pdb", "-l", f"app.kubernetes.io/instance={cluster}", "-o", "json")
    return {item["metadata"]["name"]: item for item in json.loads(out)["items"]}


def has_only_replset_pdb(cluster: str) -> bool:
    return list(read_pdbs(cluster)) == [f"{cluster}-rs0"]


def read_template(sts: str) -> dict[str, Any]:
    """The pod template of a StatefulSet."""
    out = kubectl_bin("get", "statefulset", sts, "-o", "jsonpath={.spec.template}")
    template: dict[str, Any] = json.loads(out)
    return template


def set_init_image(template: dict[str, Any], old: str, new: str) -> dict[str, Any]:
    """The template with the mongo-init image changed from old to new."""
    expected = copy.deepcopy(template)
    init = next(c for c in expected["spec"]["initContainers"] if c["name"] == "mongo-init")
    assert init["image"] == old, f"mongo-init runs {init['image']}, expected {old}"
    init["image"] = new
    return expected


def without_pod_placement(conf: dict[str, Any]) -> dict[str, Any]:
    """rs.conf() without what a restarted pod may change: its node, and so the conf version."""
    conf = copy.deepcopy(conf)
    conf.pop("version")
    for member in conf["members"]:
        for tag in ("nodeName", "region", "zone"):
            member.get("tags", {}).pop(tag, None)
    return conf


class TestUpgradeReplsetRoles:
    """Upgrade from 1.24.0 with an arbiter, a non-voting and a hidden member, then convert the
    upgraded cluster to instances[]."""

    @pytest.mark.dependency()
    def test_create_clusters_on_old_operator(
        self,
        config: UpgradeConfig,
        crs: dict[str, dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Create the clusters on 1.24.0 and check the PDBs that version creates"""
        assert get_operator_image() == released_operator_image(OLD_VERSION)

        for cr in crs.values():
            apply_cr(cr)
        for cluster, mongods in MONGODS.items():
            wait_for_running(f"{cluster}-rs0", mongods)
            wait_members(psmdb_client, cluster, config.namespace, config.members(cluster))
            create_app_user(psmdb_client, cluster, config.namespace)

            components = ["mongod"]
            if cluster == ROLES:
                components += ["arbiter", "nonVoting", "hidden"]
            budgets = {
                name: pdb["spec"].get("maxUnavailable") for name, pdb in read_pdbs(cluster).items()
            }
            assert budgets == {f"{cluster}-{component}-rs0": 1 for component in components}
        self.check_data(config, test_paths, psmdb_client, 1, list(MONGODS))

    @pytest.mark.dependency(
        depends=["TestUpgradeReplsetRoles::test_create_clusters_on_old_operator"]
    )
    def test_upgrade_operator(
        self,
        config: UpgradeConfig,
        crs: dict[str, dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Upgrade CRD, RBAC and operator and keep crVersion: pods and members stay the same"""
        before = {cluster: snapshot(cluster, WORKLOAD_KINDS) for cluster in MONGODS}
        confs = {c: read_rs_conf(psmdb_client, c, config.namespace) for c in MONGODS}

        upgrade_operator(test_paths["src_dir"])
        assert get_operator_image() == os.environ["IMAGE"]

        # Only the new operator creates this PDB, so it has reconciled each cluster.
        for cluster in MONGODS:
            wait_until(
                f"pdb {cluster}-rs0 to replace the PDBs of {OLD_VERSION}",
                partial(has_only_replset_pdb, cluster),
                timeout=300,
            )

        # A field outside the pod template, to prove that the operator handles a new generation.
        for cluster, cr in crs.items():
            generation = read_cr(cluster)["metadata"]["generation"]
            cr["spec"]["upgradeOptions"]["schedule"] = "0 3 * * *"
            apply_cr(cr)
            assert read_cr(cluster)["metadata"]["generation"] > generation
            wait_cluster_observed(cluster, timeout=300)

        assert_unchanged(before, WORKLOAD_KINDS)
        for cluster in MONGODS:
            wait_cluster_observed(cluster, timeout=60)
            assert read_cr(cluster)["spec"]["crVersion"] == OLD_VERSION
            diff = render_yaml_diff(
                confs[cluster],
                read_rs_conf(psmdb_client, cluster, config.namespace),
                f"on {OLD_VERSION}",
                f"rs.conf() of {cluster}",
            )
            assert not diff, diff
        self.check_data(config, test_paths, psmdb_client, 2, list(MONGODS))

    @pytest.mark.dependency(depends=["TestUpgradeReplsetRoles::test_upgrade_operator"])
    @pytest.mark.parametrize("cluster", list(DEFAULT_PDB))
    def test_default_pdb(self, cluster: str) -> None:
        """Check the default PDB that the new operator creates for each cluster"""
        max_unavailable, pods = DEFAULT_PDB[cluster]
        expected = {"maxUnavailable": max_unavailable, "pods": pods, "allowed": max_unavailable}
        actual: dict[str, Any] = {}

        def settled() -> bool:
            pdb = read_pdbs(cluster)[f"{cluster}-rs0"]
            actual.update(
                maxUnavailable=pdb["spec"].get("maxUnavailable"),
                pods=pdb["status"].get("expectedPods"),
                allowed=pdb["status"].get("disruptionsAllowed"),
            )
            return actual == expected

        try:
            wait_until(f"pdb {cluster}-rs0 to be {expected}", settled, timeout=60)
        except TimeoutError as e:
            raise AssertionError(f"pdb {cluster}-rs0 is {actual}, expected {expected}") from e

    # The next steps do not depend on test_default_pdb: its expected values are an open question.
    @pytest.mark.dependency(depends=["TestUpgradeReplsetRoles::test_upgrade_operator"])
    def test_upgrade_cr_version(
        self,
        config: UpgradeConfig,
        crs: dict[str, dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Set the current crVersion: one rolling restart, only for the new init image"""
        new_version = get_cr_version()
        assert read_cr(ROLES)["spec"]["crVersion"] == OLD_VERSION != new_version

        before = snapshot(ROLES)
        conf = read_rs_conf(psmdb_client, ROLES, config.namespace)
        generations = {sts: sts_generation(sts) for sts in ROLES_STATEFULSETS}
        # The operator takes the init image from its own image, with the tag of the crVersion
        # while that is older (pkg/psmdb/init/init.go). spec.initImage would hide the restart.
        templates = {
            sts: set_init_image(
                read_template(sts), released_operator_image(OLD_VERSION), os.environ["IMAGE"]
            )
            for sts in ROLES_STATEFULSETS
        }

        crs[ROLES]["spec"]["crVersion"] = new_version
        apply_cr(crs[ROLES])
        for sts, generation in generations.items():
            wait_for_sts_rollout(sts, generation + 1, timeout=900)
        wait_cluster_observed(ROLES)

        diffs = [
            render_yaml_diff(template, read_template(sts), "template with the new init image", sts)
            for sts, template in templates.items()
        ]
        assert not any(diffs), "\n".join(filter(None, diffs))

        after = snapshot(ROLES)
        assert after.keys() == before.keys()
        # Also shows that the checks for "no restart" in this test can see a restart.
        kept = [n for n in after if n.startswith("Pod/") and after[n]["uid"] == before[n]["uid"]]
        assert not kept, f"pods that still run the old template: {kept}"
        restarted = ("Pod/", "StatefulSet/")
        diff = render_yaml_diff(
            {name: obj for name, obj in before.items() if not name.startswith(restarted)},
            {name: obj for name, obj in after.items() if not name.startswith(restarted)},
            "before",
            "objects other than pods and StatefulSets",
        )
        assert not diff, diff

        wait_members(psmdb_client, ROLES, config.namespace, config.members(ROLES))
        diff = render_yaml_diff(
            without_pod_placement(conf),
            without_pod_placement(read_rs_conf(psmdb_client, ROLES, config.namespace)),
            "before",
            f"rs.conf() of {ROLES}",
        )
        assert not diff, diff
        self.check_data(config, test_paths, psmdb_client, 3, [ROLES])

    @pytest.mark.dependency(depends=["TestUpgradeReplsetRoles::test_upgrade_cr_version"])
    def test_convert_to_instances(
        self,
        config: UpgradeConfig,
        crs: dict[str, dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Convert the upgraded cluster to instances[]: nothing changes"""
        assert_format(ROLES, [])
        apply_without_change(
            psmdb_client,
            config.namespace,
            [to_instances(crs[ROLES])],
            ["mongod", "nonVoting", "arbiter", "hidden"],
        )
        self.check_data(config, test_paths, psmdb_client, 4, [ROLES])

    @staticmethod
    def check_data(
        config: UpgradeConfig,
        test_paths: Paths,
        client: MongoManager,
        count: int,
        clusters: list[str],
    ) -> None:
        """Check the members, then write document `count` and read all from every data member"""
        for cluster in clusters:
            members = config.members(cluster)
            wait_members(client, cluster, config.namespace, members)
            write_and_read_everywhere(
                client, cluster, config.namespace, members, test_paths["test_dir"], count
            )
