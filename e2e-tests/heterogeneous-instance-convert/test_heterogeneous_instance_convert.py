#!/usr/bin/env python3

import logging
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any

import pytest
import yaml
from lib.config import render_cluster_config
from lib.kubectl import kubectl_bin, wait_for_running
from lib.mongo import MongoManager
from lib.topology_change import (
    Member,
    apply_cr,
    apply_without_change,
    assert_format,
    create_app_user,
    members_with_side_roles,
    to_instances,
    wait_members,
    write_and_read_everywhere,
)
from lib.utils import Paths

logger = logging.getLogger(__name__)

INSTANCES = ["mongod", "nonVoting", "arbiter", "hidden"]


@dataclass(frozen=True)
class ConvertConfig:
    namespace: str
    # cluster name -> number of mongod pods. Each cluster also has one arbiter, one non-voting
    # and one hidden member. "even" needs unsafeFlags.replsetSize.
    mongods: dict[str, int] = field(default_factory=lambda: {"roles": 4, "even": 2})

    def members(self, cluster: str) -> dict[str, Member]:
        return members_with_side_roles(cluster, self.mongods[cluster])


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> ConvertConfig:
    """Configuration for tests"""
    return ConvertConfig(namespace=create_infra("heterogeneous-instance-convert"))


@pytest.fixture(scope="class", autouse=True)
def setup_tests(test_paths: Paths, config: ConvertConfig) -> None:
    """Setup test environment"""
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")


@pytest.fixture(scope="class")
def legacy_crs(test_paths: Paths, config: ConvertConfig) -> list[dict[str, Any]]:
    """The clusters in the old CR format, with the images under test."""
    return [
        yaml.safe_load(render_cluster_config(f"{test_paths['test_dir']}/conf/{cluster}.yml"))
        for cluster in config.mongods
    ]


class TestHeterogeneousInstanceConvert:
    """Rewriting a running cluster from size/arbiter/nonvoting/hidden to instances[] with the
    reserved names, and back, changes nothing in Kubernetes or MongoDB."""

    @pytest.mark.dependency()
    def test_create_clusters(
        self,
        config: ConvertConfig,
        legacy_crs: list[dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Create both clusters in the old format and wait until votes are settled"""
        for cr in legacy_crs:
            apply_cr(cr)
        for cluster, mongods in config.mongods.items():
            wait_for_running(f"{cluster}-rs0", mongods)
            assert_format(cluster, [])
            wait_members(psmdb_client, cluster, config.namespace, config.members(cluster))
            create_app_user(psmdb_client, cluster, config.namespace)
        self.check_data(config, test_paths, psmdb_client, 1)

    @pytest.mark.dependency(depends=["TestHeterogeneousInstanceConvert::test_create_clusters"])
    def test_convert_to_instances(
        self,
        config: ConvertConfig,
        legacy_crs: list[dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Convert both clusters to instances[]: no restart, no reconfiguration, same PDB"""
        converted = [to_instances(cr) for cr in legacy_crs]
        apply_without_change(psmdb_client, config.namespace, converted, INSTANCES)
        self.check_data(config, test_paths, psmdb_client, 2)

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceConvert::test_convert_to_instances"]
    )
    def test_convert_back(
        self,
        config: ConvertConfig,
        legacy_crs: list[dict[str, Any]],
        test_paths: Paths,
        psmdb_client: MongoManager,
    ) -> None:
        """Convert both clusters back to the old format: again nothing changes"""
        apply_without_change(psmdb_client, config.namespace, legacy_crs, [])
        self.check_data(config, test_paths, psmdb_client, 3)

    @staticmethod
    def check_data(
        config: ConvertConfig, test_paths: Paths, client: MongoManager, count: int
    ) -> None:
        """Check the members, then write document `count` and read all from every data member"""
        for cluster in config.mongods:
            members = config.members(cluster)
            wait_members(client, cluster, config.namespace, members)
            write_and_read_everywhere(
                client, cluster, config.namespace, members, test_paths["test_dir"], count
            )
