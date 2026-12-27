#!/usr/bin/env python3

import logging
from collections.abc import Callable

import pytest
from lib.cert_manager import deploy_cmctl, renew_certificate
from lib.config import apply_cluster, compare_kubectl
from lib.kubectl import (
    kubectl_bin,
    sts_generation,
    wait_cluster_consistency,
    wait_cluster_observed,
    wait_for_running,
    wait_for_sts_rollout,
)
from lib.utils import Paths, get_cr_version

logger = logging.getLogger(__name__)

pytestmark = pytest.mark.usefixtures("no_cert_race_workaround")

CLUSTER = "some-name"
STATEFULSETS = (f"{CLUSTER}-rs0", f"{CLUSTER}-cfg")


def _wait_cluster() -> None:
    wait_for_running(f"{CLUSTER}-rs0", 3)
    wait_for_running(f"{CLUSTER}-cfg", 3, False)
    wait_for_running(f"{CLUSTER}-mongos", 3)
    wait_cluster_consistency(CLUSTER)


def _check_generation(expected: int) -> None:
    for sts in STATEFULSETS:
        assert sts_generation(sts) == expected, f"statefulset/{sts} generation"


def _wait_generation(expected: int) -> None:
    """Wait until both StatefulSets roll out a change, then check it bumped them to `expected`."""
    for sts in STATEFULSETS:
        wait_for_sts_rollout(sts, min_generation=expected)
    _wait_cluster()
    _check_generation(expected)


class TestUpgradeMinorShardedTLS:
    """A sharded TLS cluster created at the previous version is upgraded to the current one,
    then both certificates are renewed.

    The upgrade does not change the StatefulSets, so it keeps their generation; each renewal
    restarts the pods once and bumps it by one.
    """

    @pytest.fixture(scope="class")
    def namespace(self, create_infra: Callable[[str], str]) -> str:
        return create_infra("upgrade-minor-sharded-tls")

    @pytest.fixture(scope="class", autouse=True)
    def setup_tests(
        self,
        namespace: str,
        test_paths: Paths,
        deploy_cert_manager: Callable[..., None],
    ) -> None:
        deploy_cert_manager()
        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/client_with_tls.yml")
        deploy_cmctl(test_paths["src_dir"], test_paths["conf_dir"])

    @pytest.mark.dependency()
    def test_create_cluster_at_previous_version(self, test_paths: Paths) -> None:
        apply_cluster(f"{test_paths['test_dir']}/conf/{CLUSTER}.yml")
        _wait_cluster()
        wait_cluster_observed(CLUSTER)
        _check_generation(1)

    @pytest.mark.dependency(
        depends=["TestUpgradeMinorShardedTLS::test_create_cluster_at_previous_version"]
    )
    def test_upgrade_keeps_statefulsets(self) -> None:
        version = get_cr_version()
        logger.info(f"Upgrading {CLUSTER} to crVersion {version}")
        kubectl_bin(
            "patch",
            "psmdb",
            CLUSTER,
            "--type=merge",
            "--patch",
            f'{{"spec": {{"crVersion": "{version}"}}}}',
        )
        wait_cluster_observed(CLUSTER)
        _wait_cluster()
        _check_generation(1)

    @pytest.mark.dependency(
        depends=["TestUpgradeMinorShardedTLS::test_upgrade_keeps_statefulsets"]
    )
    def test_renew_certificates(self) -> None:
        renew_certificate(f"{CLUSTER}-ssl")
        _wait_generation(2)
        renew_certificate(f"{CLUSTER}-ssl-internal")
        _wait_generation(3)

    @pytest.mark.dependency(depends=["TestUpgradeMinorShardedTLS::test_renew_certificates"])
    def test_config_after_upgrade_and_renewal(self, namespace: str, test_paths: Paths) -> None:
        test_dir = test_paths["test_dir"]
        for sts in STATEFULSETS:
            compare_kubectl(test_dir, f"service/{sts}", namespace)
            # _check_generation checks the generation, so the compare files leave it out.
            compare_kubectl(test_dir, f"statefulset/{sts}", namespace, skip_generation_check=True)
