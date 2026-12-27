#!/usr/bin/env python3

import json
import logging
import time
from collections.abc import Callable
from dataclasses import dataclass

import pytest
from lib.cert_manager import deploy_cmctl, renew_certificate
from lib.config import apply_cluster, compare_kubectl
from lib.kubectl import (
    kubectl_bin,
    wait_for_cluster_state,
    wait_for_running,
)
from lib.utils import Paths

logger = logging.getLogger(__name__)

pytestmark = pytest.mark.usefixtures("no_cert_race_workaround")

CLUSTER = "some-name"


@dataclass(frozen=True)
class TLSCertManagerConfig:
    namespace: str
    cluster: str


def _wait_all_started(cluster: str) -> None:
    wait_for_running(f"{cluster}-rs0", 3)
    wait_for_running(f"{cluster}-cfg", 3, False)
    wait_for_running(f"{cluster}-mongos", 3)


def _check_tls_secret(secret_name: str) -> None:
    data = json.loads(kubectl_bin("get", f"secrets/{secret_name}", "-o", "json"))
    for key in ("ca.crt", "tls.crt", "tls.key"):
        assert data.get("data", {}).get(key), f"Secret {secret_name} missing data key {key}"


def _pause_cluster(cluster_name: str) -> None:
    logger.info(f"Pausing cluster {cluster_name}")
    kubectl_bin(
        "patch",
        "psmdb",
        cluster_name,
        "--type",
        "merge",
        "-p",
        '{"spec": {"pause": true}}',
    )


def _unpause_cluster(cluster_name: str) -> None:
    logger.info(f"Unpausing cluster {cluster_name}")
    kubectl_bin(
        "patch",
        "psmdb",
        cluster_name,
        "--type",
        "merge",
        "-p",
        '{"spec": {"pause": false}}',
    )


def _disable_tls(cluster_name: str) -> None:
    logger.info(f"Disabling TLS for cluster {cluster_name}")
    kubectl_bin(
        "patch",
        "psmdb",
        cluster_name,
        "--type",
        "merge",
        "-p",
        '{"spec": {"unsafeFlags": {"tls": true}, "tls": {"mode": "disabled"}}}',
    )


class TestOperatorManagedCertManager:
    """Test operator-managed cert-manager certificates, renewal, and TLS disable.

    Deploys without custom issuers/certs so the operator creates its own,
    then renews certificates and disables TLS.
    """

    @pytest.fixture(scope="class", autouse=True)
    def config(self, create_infra: Callable[[str], str]) -> TLSCertManagerConfig:
        return TLSCertManagerConfig(
            namespace=create_infra("tls-issue-cert-mgr"),
            cluster=CLUSTER,
        )

    @pytest.fixture(scope="class", autouse=True)
    def setup_tests(
        self,
        config: TLSCertManagerConfig,
        test_paths: Paths,
        deploy_cert_manager: Callable[..., None],
    ) -> None:
        deploy_cert_manager()
        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
        kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/client_with_tls.yml")
        deploy_cmctl(test_paths["src_dir"], test_paths["conf_dir"])

    @pytest.mark.dependency()
    def test_operator_creates_certificates(
        self, config: TLSCertManagerConfig, test_paths: Paths
    ) -> None:
        """Operator creates its own certs when no custom ones exist."""
        cluster = config.cluster
        test_dir = test_paths["test_dir"]
        ns = config.namespace

        apply_cluster(f"{test_dir}/conf/{cluster}.yml")
        _wait_all_started(cluster)

        for component in ("rs0", "cfg", "mongos"):
            compare_kubectl(test_dir, f"statefulset/{cluster}-{component}", ns)

        _check_tls_secret(f"{cluster}-ssl")

        compare_kubectl(test_dir, f"issuer/{cluster}-psmdb-ca-issuer", ns)
        compare_kubectl(test_dir, f"issuer/{cluster}-psmdb-issuer", ns)
        compare_kubectl(test_dir, f"certificate/{cluster}-ssl", ns)
        compare_kubectl(test_dir, f"certificate/{cluster}-ssl-internal", ns)

    @pytest.mark.dependency(
        depends=["TestOperatorManagedCertManager::test_operator_creates_certificates"]
    )
    def test_certificate_renewal(self, config: TLSCertManagerConfig, test_paths: Paths) -> None:
        """Renew both certificates and validate the cluster recovers."""
        cluster = config.cluster
        test_dir = test_paths["test_dir"]
        ns = config.namespace

        renew_certificate(f"{cluster}-ssl")
        time.sleep(10)
        _wait_all_started(cluster)

        renew_certificate(f"{cluster}-ssl-internal")
        time.sleep(10)
        _wait_all_started(cluster)

        compare_kubectl(test_dir, f"issuer/{cluster}-psmdb-ca-issuer", ns)
        compare_kubectl(test_dir, f"issuer/{cluster}-psmdb-issuer", ns)
        compare_kubectl(test_dir, f"certificate/{cluster}-ssl", ns)
        compare_kubectl(test_dir, f"certificate/{cluster}-ssl-internal", ns)

    @pytest.mark.dependency(depends=["TestOperatorManagedCertManager::test_certificate_renewal"])
    def test_disable_tls(self, config: TLSCertManagerConfig, test_paths: Paths) -> None:
        """Pause cluster, disable TLS, unpause, validate statefulsets."""
        cluster = config.cluster
        test_dir = test_paths["test_dir"]
        ns = config.namespace

        _pause_cluster(cluster)
        wait_for_cluster_state(cluster, "paused")

        _disable_tls(cluster)

        _unpause_cluster(cluster)
        wait_for_cluster_state(cluster, "ready")

        for component in ("rs0", "cfg", "mongos"):
            compare_kubectl(
                test_dir,
                f"statefulset/{cluster}-{component}",
                ns,
                postfix="-tls-disabled",
                skip_generation_check=True,
            )
