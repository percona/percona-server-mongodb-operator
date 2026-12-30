#!/usr/bin/env python3

import json
import logging
from collections.abc import Callable, Generator
from typing import Any

import pytest
import yaml
from lib import instances, members
from lib.config import render_cluster_config
from lib.kubectl import detect_platform, kubectl_bin, wait_cluster_observed
from lib.members import Replset
from lib.mongo import MongoManager
from lib.utils import Paths

logger = logging.getLogger(__name__)

PSMDB = "tiered"
SIZES = {"hot": "1Gi", "cold": "2Gi"}
NEW_COLD_SIZE = "3Gi"

# Parameters that turn a copy of the default StorageClass into a faster one, by provisioner.
# With any other provisioner the two classes differ only by name, which is enough to check
# that each group gets its own class.
FAST_PARAMETERS = {
    "pd.csi.storage.gke.io": {"type": "pd-ssd"},
    "disk.csi.azure.com": {"skuname": "Premium_LRS"},
    "ebs.csi.aws.com": {"type": "gp3"},
}

# EKS has no default StorageClass that can grow a volume, so pvc-resize brings its own too.
EKS_BASE = {
    "provisioner": "ebs.csi.aws.com",
    "parameters": {"type": "gp2"},
    "reclaimPolicy": "Delete",
    "volumeBindingMode": "WaitForFirstConsumer",
    "allowVolumeExpansion": True,
}


@pytest.fixture(scope="class", autouse=True)
def namespace(create_infra: Callable[[str], str], test_paths: Paths) -> str:
    """Deploy the operator and the user secrets"""
    name = create_infra("heterogeneous-instance-storage")
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")
    return name


@pytest.fixture(scope="class")
def replset(namespace: str, psmdb_client: MongoManager) -> Replset:
    return Replset(psmdb_client, namespace, PSMDB)


def base_storage_class() -> dict[str, Any]:
    """The StorageClass both test classes are copied from"""
    if detect_platform() == "eks":
        return EKS_BASE
    for item in json.loads(kubectl_bin("get", "storageclass", "-o", "json"))["items"]:
        annotations = item["metadata"].get("annotations", {})
        if annotations.get("storageclass.kubernetes.io/is-default-class") == "true":
            return dict(item)
    raise AssertionError("the cluster has no default StorageClass")


@pytest.fixture(scope="class")
def storage_classes(namespace: str) -> Generator[dict[str, str]]:
    """Create a fast and a standard StorageClass. Returns the class name by group"""
    base = base_storage_class()
    parameters: dict[str, str] = base.get("parameters") or {}
    fast = FAST_PARAMETERS.get(base["provisioner"], {})
    kept = {key: value for key, value in parameters.items() if key.lower() not in fast}

    # Cluster-scoped, so the names carry the unique suffix of the namespace.
    suffix = namespace.rsplit("-", 1)[-1]
    names = {"hot": f"e2e-fast-{suffix}", "cold": f"e2e-standard-{suffix}"}
    try:
        for group, params in (("hot", {**kept, **fast}), ("cold", parameters)):
            storage_class = {
                "apiVersion": "storage.k8s.io/v1",
                "kind": "StorageClass",
                "metadata": {"name": names[group]},
                "provisioner": base["provisioner"],
                "parameters": params,
                "reclaimPolicy": base.get("reclaimPolicy", "Delete"),
                "volumeBindingMode": base.get("volumeBindingMode", "Immediate"),
                "allowVolumeExpansion": base.get("allowVolumeExpansion", False),
            }
            kubectl_bin("create", "-f", "-", input_data=yaml.dump(storage_class))
        yield names
    finally:
        kubectl_bin("delete", "storageclass", *names.values(), "--ignore-not-found")


def read_pvcs() -> dict[str, dict[str, str]]:
    """UID, class, requested size and actual size of every PVC"""
    items = json.loads(kubectl_bin("get", "pvc", "-o", "json"))["items"]
    return {
        pvc["metadata"]["name"]: {
            "uid": pvc["metadata"]["uid"],
            "class": pvc["spec"]["storageClassName"],
            "requested": pvc["spec"]["resources"]["requests"]["storage"],
            "capacity": pvc["status"].get("capacity", {}).get("storage", ""),
        }
        for pvc in items
    }


class TestHeterogeneousInstanceStorage:
    """D4: groups of one replica set on different StorageClasses and volume sizes"""

    @pytest.mark.dependency()
    def test_each_group_gets_its_storage(
        self, replset: Replset, storage_classes: dict[str, str], test_paths: Paths
    ) -> None:
        """Every PVC has the class and the size of its group, every member has the data"""
        cr = yaml.safe_load(
            render_cluster_config(f"{test_paths['test_dir']}/conf/{PSMDB}-rs0.yml")
        )
        for instance in cr["spec"]["replsets"][0]["instances"]:
            claim = instance["volumeSpec"]["persistentVolumeClaim"]
            claim["storageClassName"] = storage_classes[instance["name"]]
        kubectl_bin("apply", "-f", "-", input_data=yaml.dump(cr))
        instances.wait_for_instances_running(PSMDB)

        pvcs = read_pvcs()
        for name, group in replset.groups().items():
            for pvc in group.pvcs:
                got = pvcs[pvc]
                assert got["class"] == storage_classes[name], f"{pvc}: {got}"
                assert got["requested"] == got["capacity"] == SIZES[name], f"{pvc}: {got}"

        replset.create_app_user()
        replset.insert(1)
        replset.check_ids([1], replset.data_pods())

    @pytest.mark.dependency(
        depends=["TestHeterogeneousInstanceStorage::test_each_group_gets_its_storage"]
    )
    def test_resize_changes_only_one_group(
        self, replset: Replset, storage_classes: dict[str, str]
    ) -> None:
        """Growing the volumes of cold leaves the volumes and the pods of hot alone"""
        expandable = kubectl_bin(
            "get", "sc", storage_classes["cold"], "-o", "jsonpath={.allowVolumeExpansion}"
        )
        if expandable != "true":
            pytest.skip("the default StorageClass of this cluster can't grow volumes")

        hot, cold = replset.groups()["hot"], replset.groups()["cold"]
        pvcs_before = read_pvcs()
        before = members.snapshot(PSMDB)

        instances.set_instance_field(
            PSMDB,
            "cold",
            "/volumeSpec/persistentVolumeClaim/resources/requests/storage",
            NEW_COLD_SIZE,
        )

        def resized() -> bool:
            sizes = {pvc: read_pvcs()[pvc]["capacity"] for pvc in cold.pvcs}
            # The operator recreates the StatefulSet at the end: the claim template is immutable.
            template = kubectl_bin(
                "get",
                "sts",
                cold.statefulset,
                "--ignore-not-found",
                "-o",
                "jsonpath={.spec.volumeClaimTemplates[0].spec.resources.requests.storage}",
            )
            logger.info(f"cold volumes: {sizes}, claim template: {template or 'no statefulset'}")
            return set(sizes.values()) == {NEW_COLD_SIZE} and template == NEW_COLD_SIZE

        instances.wait_until(f"cold volumes to grow to {NEW_COLD_SIZE}", resized, timeout=900)
        wait_cluster_observed(PSMDB)

        pvcs_after = read_pvcs()
        for pvc in hot.pvcs:
            assert pvcs_after[pvc] == pvcs_before[pvc], f"{pvc} changed: {pvcs_after[pvc]}"
        for pvc in cold.pvcs:
            assert pvcs_after[pvc]["uid"] == pvcs_before[pvc]["uid"], f"{pvc} was recreated"

        after = members.snapshot(PSMDB)
        members.assert_untouched(before, after, hot)
        for pod in cold.pods:
            assert (after.pods[pod].uid, after.pods[pod].restarts) == (
                before.pods[pod].uid,
                before.pods[pod].restarts,
            ), f"growing the volume restarted {pod}"

        replset.insert(2)
        replset.check_ids([1, 2], replset.data_pods())
