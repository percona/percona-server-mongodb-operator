import json
import logging
import os
import re
from pathlib import Path
from typing import Any

from deepdiff import DeepDiff

from .allure_support import step
from .instances import read_instance_groups
from .kubectl import kubectl_bin
from .utils import render_yaml_diff, retry

logger = logging.getLogger(__name__)

# Certificates mounted by conf/client-70-tls.yml.
_TLS_FLAGS = (
    "--tls",
    "--tlsCAFile",
    "/etc/mongodb-ssl/ca.crt",
    "--tlsCertificateKeyFile",
    "/tmp/tls.pem",
    "--tlsAllowInvalidHostnames",
)


def service_uri(
    service: str, namespace: str, user: str = "myApp", password: str = "myPass"
) -> str:
    """URI of a replset or mongos service, for example some-name-rs0."""
    return f"{user}:{password}@{service}.{namespace}"


def member_uri(
    replset: str,
    index: int | str,
    namespace: str,
    user: str = "myApp",
    password: str = "myPass",
) -> str:
    """URI of one replset member pod, for example some-name-rs0-1 or some-name-rs0-nv-0."""
    return f"{user}:{password}@{replset}-{index}.{replset}.{namespace}"


def data_members(cluster: str, replset: str = "rs0") -> list[str]:
    """Pod suffixes of the data-bearing members of a replset, read from the live CR.

    Regular members are "0", "1", ...; non-voting and hidden ones are "nv-0" and
    "hidden-0", and a custom instances[] group "hot" has "hot-0". The arbiter holds no
    data, so it is left out. Pass each suffix to member_uri.
    """
    cr = json.loads(kubectl_bin("get", "psmdb", cluster, "-o", "json"))
    rs = next((r for r in cr["spec"]["replsets"] if r["name"] == replset), None)
    assert rs, f"psmdb/{cluster} has no replset {replset}"

    if rs.get("instances"):
        prefix = f"{cluster}-{replset}-"
        return [
            pod.removeprefix(prefix)
            for group in read_instance_groups(cluster, replset)
            if group.data_bearing
            for pod in group.pods
        ]

    members = [str(i) for i in range(rs["size"])]
    for kind, prefix in (("nonvoting", "nv"), ("hidden", "hidden")):
        spec = rs.get(kind) or {}
        if spec.get("enabled"):
            members += [f"{prefix}-{i}" for i in range(spec.get("size", 0))]
    return members


class MongoManager:
    def __init__(self, client: str, tls: bool = False):
        self.client = client
        self.tls = tls

    @step("mongosh {uri}: {command}")
    def run_mongosh(
        self,
        command: str,
        uri: str,
        driver: str = "mongodb+srv",
        suffix: str = ".svc.cluster.local",
        mongo_flag: str = "",
        timeout: int = 30,
        check: bool = True,
        replica_set: str | None = None,
        direct: bool = False,
    ) -> str:
        """Execute mongosh command in PSMDB client container.

        `replica_set` defaults to the name guessed from the URI; pass "" to drop the
        parameter entirely, which is what mongos needs.

        With direct, the connection is pinned to the host in the URI instead of
        being handed to replica set discovery. Discovery routes reads by the
        topology the seed reports, so it is the wrong tool for asserting what a
        particular member holds -- and for a hidden member, which never appears
        in that topology, it does not reach it at all.
        """
        params = [] if self.tls else ["ssl=false"]
        if direct:
            if replica_set:
                raise ValueError("direct and replica_set are mutually exclusive")
            params += ["directConnection=true", "readPreference=secondaryPreferred"]
            driver = "mongodb"
        else:
            if replica_set is None:
                replica_set = "cfg" if "cfg" in uri else "rs0"
            if replica_set:
                params.append(f"replicaSet={replica_set}")
        query = f"?{'&'.join(params)}" if params else ""
        connection_string = f"{driver}://{uri}{suffix}/admin{query}"

        flags = [*_TLS_FLAGS] if self.tls else []
        flags += mongo_flag.split()

        result = kubectl_bin(
            "exec",
            self.client,
            "--",
            "timeout",
            str(timeout),
            "env",
            "HOME=/tmp",
            "mongosh",
            connection_string,
            *flags,
            "--eval",
            command,
            "--quiet",
            check=check,
            return_stderr=not check,
        )
        return result

    @step("Compare permissions of {uri} with role {expected_role}")
    def compare_mongo_user(self, uri: str, expected_role: str, test_dir: str) -> None:
        """Compare MongoDB user permissions"""

        def get_expected_file(test_dir: str, user: str) -> Any:
            """Get the appropriate expected file based on MongoDB version"""
            base_path = Path(test_dir) / "compare"
            base_file = base_path / f"{user}.json"

            image_mongod = os.environ.get("IMAGE_MONGOD", "")
            version_mappings = [("8.3", "-83"), ("8.0", "-80"), ("7.0", "-70")]

            for version, suffix in version_mappings:
                if version in image_mongod:
                    version_file = base_path / f"{user}{suffix}.json"
                    if version_file.exists():
                        logger.info(f"Using version-specific file: {version_file}")
                        with open(version_file) as f:
                            return json.load(f)

            if base_file.exists():
                logger.info(f"Using base file: {base_file}")
                with open(base_file) as f:
                    return json.load(f)
            else:
                raise FileNotFoundError(f"Expected file not found: {base_file}")

        def clean_mongo_json(data: dict[str, Any]) -> dict[str, Any]:
            """Remove timestamps and metadata from MongoDB response"""

            def remove_timestamps(obj: Any) -> Any:
                if isinstance(obj, dict):
                    return {
                        k: remove_timestamps(v)
                        for k, v in obj.items()
                        if k not in {"ok", "$clusterTime", "operationTime", "uuid"}
                    }
                elif isinstance(obj, list):
                    return [remove_timestamps(v) for v in obj]
                elif isinstance(obj, str):
                    return re.sub(
                        r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}[\+\-]\d{4}", "", obj
                    )
                else:
                    return obj

            cleaned = remove_timestamps(data)
            if not isinstance(cleaned, dict):
                raise TypeError("Expected cleaned MongoDB response to be a dict")
            return cleaned

        result = retry(
            lambda: self.run_mongosh(
                "EJSON.stringify(db.runCommand({connectionStatus:1,showPrivileges:true}))",
                uri,
            )
        )
        actual_data = clean_mongo_json(json.loads(result))
        expected_data = get_expected_file(test_dir, expected_role)

        diff = DeepDiff(expected_data, actual_data, ignore_order=True)
        assert not diff, (
            render_yaml_diff(
                expected_data, actual_data, expected_role, "mongodb user permissions", True
            )
            or diff.pretty()
        )

    @step("Compare result of {command} on {uri}")
    def compare_mongo_cmd(
        self,
        command: str,
        uri: str,
        database: str = "myApp",
        collection: str = "test",
        sort: str = "",
        test_file: str = "",
        retries: int = 3,
        retry_delay: int = 10,
        replica_set: str | None = None,
        direct: bool = False,
    ) -> None:
        """Compare MongoDB command output.

        With direct, the read is served by the host in the URI rather than by
        whichever member replica set discovery picks.
        """
        full_cmd = f"{collection}.{command}"
        if sort:
            full_cmd = f"{collection}.{command}.{sort}"

        logger.info(f"Running: {full_cmd} on db {database}")

        with open(test_file) as file:
            expected = json.load(file)

        mongo_expr = f"EJSON.stringify(db.getSiblingDB('{database}').{full_cmd})"

        def _compare() -> None:
            result = json.loads(
                self.run_mongosh(
                    mongo_expr, uri, "mongodb", replica_set=replica_set, direct=direct
                )
            )
            logger.info(f"MongoDB output: {result}")
            diff = DeepDiff(expected, result)
            assert not diff, (
                render_yaml_diff(expected, result, test_file, "mongodb output") or diff.pretty()
            )

        retry(_compare, max_attempts=retries, delay=retry_delay)

    @step("Find the primary of {cluster_name}")
    def get_mongo_primary(self, uri: str, cluster_name: str) -> str:
        """Get current MongoDB primary node"""
        primary_endpoint = self.run_mongosh("EJSON.stringify(db.hello().me)", uri)

        if cluster_name in primary_endpoint:
            return primary_endpoint.split(".")[0].replace('"', "")
        else:
            endpoint_host = primary_endpoint.split(":")[0]
            result = kubectl_bin("get", "service", "-o", "wide")

            for line in result.splitlines():
                if endpoint_host in line:
                    return line.split()[0].replace('"', "")
            raise ValueError("Primary node not found in service list")
