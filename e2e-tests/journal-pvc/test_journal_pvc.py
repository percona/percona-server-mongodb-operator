import logging
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any, ClassVar

import pytest
from lib.config import apply_cluster
from lib.journal_storage import (
    CLUSTER,
    DATA_CLAIM,
    DATA_DIR,
    JOURNAL_CLAIM,
    JOURNAL_DIR,
    RS,
    allows_volume_expansion,
    container_mounts,
    data_pvcs,
    default_storageclass,
    fill_journal,
    journal_files,
    journal_pvcs,
    journal_storage_request,
    mount_device,
    operator_logs,
    patch_autoscaling,
    patch_enable_journal_storage,
    patch_journal_storage,
    pods,
    pvc_capacity,
    pvc_exists,
    pvc_field,
    pvc_request,
    remove_journal_filler,
    remove_journal_storage,
    seed_count,
    sts_claims,
    wait_claim_size,
    wait_pvc_capacity,
    wait_sts_claims,
)
from lib.kubectl import kubectl_bin, wait_cluster_consistency, wait_for_running
from lib.mongo import MongoManager
from lib.utils import Paths, retry

logger = logging.getLogger(__name__)

# The physical and snapshot backups of a cluster with the journal on its own PVC are a separate test,
# journal-pvc-backup, so that each runs in under 25 minutes.


@dataclass(frozen=True)
class JournalPVCConfig:
    namespace: str
    cluster: str


class TestJournalPVC:
    """Run the WiredTiger journal on a dedicated PVC."""

    INITIAL_SIZE = "2Gi"
    GROWN_SIZE = "3Gi"
    AUTOSCALED_SIZE = "4Gi"
    DATA_SIZE = "3Gi"
    DATA_UIDS: ClassVar[dict[str, str]] = {}
    JOURNAL_UIDS: ClassVar[dict[str, str]] = {}

    @pytest.fixture(scope="class", autouse=True)
    @classmethod
    def config(cls, create_infra: Callable[[str], str]) -> JournalPVCConfig:
        return JournalPVCConfig(namespace=create_infra("journal-pvc"), cluster=CLUSTER)

    @pytest.fixture(scope="class", autouse=True)
    @classmethod
    def setup_tests(
        cls, config: JournalPVCConfig, test_paths: Paths, deploy_s3_storage: Any
    ) -> None:
        kubectl_bin(
            "apply",
            "-f",
            f"{test_paths['conf_dir']}/secrets.yml",
            "-f",
            f"{test_paths['conf_dir']}/s3-secret.yml",
        )

    @pytest.mark.dependency()
    def test_01_create_cluster_without_journal_pvc(self, test_paths: Paths) -> None:
        """A cluster created without journalStorage keeps the journal on the data volume."""
        apply_cluster(f"{test_paths['test_dir']}/conf/some-name.yml")
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        assert sorted(sts_claims()) == [DATA_CLAIM]
        for pvc in journal_pvcs():
            assert not pvc_exists(pvc), f"PVC {pvc} must not exist before journalStorage is set"

        for pod in pods():
            assert mount_device(pod, JOURNAL_DIR) == mount_device(pod, DATA_DIR), (
                f"{pod} must keep the journal on the data volume"
            )

        for pvc in data_pvcs():
            self.DATA_UIDS[pvc] = pvc_field(pvc, "{.metadata.uid}")

    @pytest.mark.dependency(depends=["TestJournalPVC::test_01_create_cluster_without_journal_pvc"])
    def test_02_seed_data(self, config: JournalPVCConfig, psmdb_client: MongoManager) -> None:
        """Journal-committed writes land on the data volume before the migration."""
        admin_uri = f"userAdmin:userAdmin123456@{CLUSTER}-{RS}.{config.namespace}"
        psmdb_client.run_mongosh(
            "db.createUser({user:'testWriter',pwd:'testWriter123456',"
            "roles:[{db:'journalStorage',role:'readWrite'}]})",
            admin_uri,
            driver="mongodb",
        )

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        payload = "x" * 1024
        for i in range(100):
            psmdb_client.run_mongosh(
                f"db.getSiblingDB('journalStorage').seedData.insertOne("
                f"{{idx: {i}, payload: '{payload}'}}, "
                "{writeConcern: {w: 'majority', j: true}})",
                uri,
                driver="mongodb",
            )

        for pod in pods():
            files = journal_files(pod)
            assert any(f.startswith("WiredTigerLog") for f in files), (
                f"{pod} has no WiredTiger journal files in {JOURNAL_DIR}: {files}"
            )

    @pytest.mark.dependency(depends=["TestJournalPVC::test_02_seed_data"])
    def test_03_enable_journal_pvc_in_place(
        self, config: JournalPVCConfig, psmdb_client: MongoManager
    ) -> None:
        """Enabling journalStorage migrates every member without losing data."""
        patch_enable_journal_storage(self.INITIAL_SIZE)
        wait_sts_claims([DATA_CLAIM, JOURNAL_CLAIM])
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        for pvc in journal_pvcs():
            assert pvc_field(pvc, "{.status.phase}") == "Bound", f"PVC {pvc} is not bound"
            assert pvc_capacity(pvc) == self.INITIAL_SIZE
            self.JOURNAL_UIDS[pvc] = pvc_field(pvc, "{.metadata.uid}")

        for pvc, uid in self.DATA_UIDS.items():
            assert pvc_field(pvc, "{.metadata.uid}") == uid, f"data PVC {pvc} was recreated"
            assert pvc_capacity(pvc) == self.DATA_SIZE

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        count = psmdb_client.run_mongosh(
            "db.getSiblingDB('journalStorage').seedData.countDocuments({})",
            uri,
            driver="mongodb",
        ).strip()
        assert count == "100", f"Expected 100 documents after the migration, got {count}"

    @pytest.mark.dependency(depends=["TestJournalPVC::test_03_enable_journal_pvc_in_place"])
    def test_04_journal_is_on_its_own_volume(self) -> None:
        """mongod and the backup agent mount the journal volume, carrying the old journal."""
        for pod in pods():
            assert mount_device(pod, JOURNAL_DIR) != mount_device(pod, DATA_DIR), (
                f"{pod} still keeps the journal on the data volume"
            )

            for container in ("mongod", "backup-agent"):
                mounts = container_mounts(pod, container)
                assert mounts.get(JOURNAL_CLAIM) == JOURNAL_DIR, (
                    f"container {container} in {pod} does not mount {JOURNAL_CLAIM} at {JOURNAL_DIR}"
                )

            assert container_mounts(pod, "mongod").get(DATA_CLAIM) == DATA_DIR

            files = journal_files(pod)
            assert any(f.startswith("WiredTigerLog") for f in files), (
                f"{pod} has no WiredTiger journal files in {JOURNAL_DIR}: {files}"
            )

    @pytest.mark.dependency(depends=["TestJournalPVC::test_04_journal_is_on_its_own_volume"])
    def test_05_resize_journal_pvc(self) -> None:
        """A larger request resizes the journal PVCs and leaves the data PVCs alone."""
        if not allows_volume_expansion():
            pytest.skip(
                f"default storageclass {default_storageclass()} does not allow volume expansion"
            )

        patch_journal_storage(self.GROWN_SIZE)

        for pvc in journal_pvcs():
            wait_pvc_capacity(pvc, self.GROWN_SIZE)
            assert pvc_request(pvc) == self.GROWN_SIZE

        wait_claim_size(JOURNAL_CLAIM, self.GROWN_SIZE)
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        assert sts_claims()[DATA_CLAIM] == self.DATA_SIZE
        for pvc, uid in self.DATA_UIDS.items():
            assert pvc_capacity(pvc) == self.DATA_SIZE, f"data PVC {pvc} was resized"
            assert pvc_field(pvc, "{.metadata.uid}") == uid, f"data PVC {pvc} was recreated"

    @pytest.mark.dependency(depends=["TestJournalPVC::test_05_resize_journal_pvc"])
    def test_06_shrink_is_rejected(self) -> None:
        """A smaller request is reverted instead of deleting journal PVCs."""
        current = journal_storage_request()
        patch_journal_storage("1Gi")

        logger.info("Waiting for the operator to revert the journal storage request")
        try:
            retry(
                journal_storage_request,
                max_attempts=30,
                delay=5,
                condition=lambda size: size == current,
            )
        except RuntimeError:
            pytest.fail(
                f"journal storage request is {journal_storage_request()}, expected {current}"
            )

        for pvc, uid in self.JOURNAL_UIDS.items():
            assert pvc_exists(pvc), f"PVC {pvc} must survive a rejected shrink"
            assert pvc_field(pvc, "{.metadata.uid}") == uid, f"journal PVC {pvc} was recreated"

    @pytest.mark.dependency(depends=["TestJournalPVC::test_06_shrink_is_rejected"])
    def test_07_autoscaling_grows_the_journal_pvc(self) -> None:
        """Usage above the threshold grows the journal PVC without a manual patch."""
        if not allows_volume_expansion():
            pytest.skip(
                f"default storageclass {default_storageclass()} does not allow volume expansion"
            )

        patch_autoscaling(threshold=50, growth_step="1Gi", max_size=self.AUTOSCALED_SIZE)

        try:
            for pod in pods():
                fill_journal(pod, target_percent=70)

            for pvc in journal_pvcs():
                wait_pvc_capacity(pvc, self.AUTOSCALED_SIZE)

            wait_claim_size(JOURNAL_CLAIM, self.AUTOSCALED_SIZE)
            wait_for_running(f"{CLUSTER}-{RS}", 3)
            wait_cluster_consistency(CLUSTER)

            assert journal_storage_request() == self.AUTOSCALED_SIZE, (
                "autoscaling must raise the journal request in the CR"
            )
            assert sts_claims()[DATA_CLAIM] == self.DATA_SIZE, (
                "the data claim stays below the threshold and must not grow"
            )
        finally:
            for pod in pods():
                remove_journal_filler(pod)

    @pytest.mark.dependency(depends=["TestJournalPVC::test_07_autoscaling_grows_the_journal_pvc"])
    def test_08_disabling_is_rejected(
        self, config: JournalPVCConfig, psmdb_client: MongoManager
    ) -> None:
        """Removing journalStorage from a running cluster is rejected, not applied."""
        remove_journal_storage()

        logger.info("Waiting for the operator to reject the removal")
        try:
            retry(
                operator_logs,
                max_attempts=30,
                delay=5,
                condition=lambda logs: "journalStorage can't be disabled" in logs,
            )
        except RuntimeError:
            pytest.fail("operator did not reject removing journalStorage")

        assert sorted(sts_claims()) == sorted([DATA_CLAIM, JOURNAL_CLAIM]), (
            "the journal claim template must survive a rejected removal"
        )

        for pvc, uid in self.JOURNAL_UIDS.items():
            assert pvc_exists(pvc), f"PVC {pvc} must survive a rejected removal"
            assert pvc_field(pvc, "{.metadata.uid}") == uid, f"journal PVC {pvc} was recreated"

        uri = f"testWriter:testWriter123456@{CLUSTER}-{RS}.{config.namespace}"
        count = psmdb_client.run_mongosh(
            "db.getSiblingDB('journalStorage').seedData.countDocuments({})",
            uri,
            driver="mongodb",
        ).strip()
        assert count == "100", f"Expected 100 documents, got {count}"

    @pytest.mark.dependency(depends=["TestJournalPVC::test_08_disabling_is_rejected"])
    def test_09_resync_clears_the_stale_journal(
        self, config: JournalPVCConfig, psmdb_client: MongoManager
    ) -> None:
        """A member whose data volume is wiped starts with a clean journal and resyncs."""
        patch_enable_journal_storage(journal_storage_request() or self.INITIAL_SIZE)
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        pod = pods()[-1]
        data_pvc = f"{DATA_CLAIM}-{pod}"
        journal_pvc = f"{JOURNAL_CLAIM}-{pod}"
        journal_uid = pvc_field(journal_pvc, "{.metadata.uid}")

        kubectl_bin("delete", "pvc", data_pvc, "--wait=false")
        kubectl_bin("delete", "pod", pod)
        wait_for_running(f"{CLUSTER}-{RS}", 3)
        wait_cluster_consistency(CLUSTER)

        assert pvc_field(journal_pvc, "{.metadata.uid}") == journal_uid, (
            "the journal PVC must be reused, not recreated"
        )
        init_logs = kubectl_bin("logs", pod, "-c", "journal-migration")
        assert "removing stale journal" in init_logs, (
            f"{pod} did not clear the journal left by the old data volume: {init_logs}"
        )
        assert any(f.startswith("WiredTigerLog") for f in journal_files(pod))
        assert seed_count(psmdb_client, config.namespace) == "100"
