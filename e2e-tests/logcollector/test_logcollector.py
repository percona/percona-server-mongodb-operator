#!/usr/bin/env python3

import json
import logging
import secrets
import subprocess
import time
from collections.abc import Callable
from dataclasses import dataclass
from urllib.parse import quote_plus

import pytest
from lib.config import apply_cluster
from lib.kubectl import kubectl_bin, wait_for_cluster_state, wait_for_running
from lib.utils import Paths, retry

logger = logging.getLogger(__name__)

LOG_DIR = "/data/db/logs"
LOGROTATE_CONFIG = "/opt/percona/logcollector/logrotate/logrotate.conf"
LOGROTATE_STATUS = "/tmp/e2e-logrotate.status"
CLIENT_PEM = "/tmp/logrotate-mongosh.pem"


@dataclass(frozen=True)
class LogCollectorConfig:
    namespace: str
    cluster: str


@pytest.fixture(scope="class", autouse=True)
def config(create_infra: Callable[[str], str]) -> LogCollectorConfig:
    """Configuration for tests"""
    return LogCollectorConfig(
        namespace=create_infra("logcollector"),
        cluster="logcollector",
    )


@pytest.fixture(scope="class", autouse=True)
def setup_tests(config: LogCollectorConfig, test_paths: Paths) -> None:
    """Setup test environment"""
    kubectl_bin("apply", "-f", f"{test_paths['conf_dir']}/secrets.yml")


def _exec_logrotate(pod: str, *command: str) -> str:
    return kubectl_bin("exec", pod, "-c", "logrotate", "--", *command)


def _check_pem_permissions(pod: str) -> None:
    permissions = _exec_logrotate(pod, "stat", "-c", "%a", CLIENT_PEM).strip()
    assert permissions == "600", (
        f"Expected permissions 600 for {CLIENT_PEM} on {pod}, got {permissions}"
    )


def _capture_restart_state(cluster: str) -> dict[str, object]:
    pods = json.loads(
        kubectl_bin("get", "pods", *(f"{cluster}-rs0-{i}" for i in range(3)), "-o", "json")
    )
    sts = json.loads(kubectl_bin("get", "statefulset", f"{cluster}-rs0", "-o", "json"))
    return {
        "pods": {
            pod["metadata"]["name"]: {
                "uid": pod["metadata"]["uid"],
                "restarts": {
                    c["name"]: c["restartCount"] for c in pod["status"]["containerStatuses"]
                },
            }
            for pod in pods["items"]
        },
        "currentRevision": sts["status"]["currentRevision"],
        "updateRevision": sts["status"]["updateRevision"],
    }


def _check_password_rotation(cluster: str, tls_enabled: bool) -> None:
    """Reload clusterAdmin credentials without restarting pods or containers."""
    before = _capture_restart_state(cluster)
    password = secrets.token_urlsafe(24) + "@:/%?#"
    kubectl_bin(
        "patch",
        "secret",
        "some-users",
        "--type=merge",
        "-p",
        json.dumps({"stringData": {"MONGODB_CLUSTER_ADMIN_PASSWORD": password}}),
    )

    expected = quote_plus(password)
    deadline = time.monotonic() + 180
    pending = [f"{cluster}-rs0-{i}" for i in range(3)]
    while pending and time.monotonic() < deadline:
        status = json.loads(kubectl_bin("get", "psmdb", cluster, "-o", "json"))["status"]
        assert status.get("state", "").lower() not in {"error", "failed"}, (
            f"Cluster failed during password rotation: {status}"
        )
        pending = [
            pod
            for pod in pending
            if _exec_logrotate(
                pod,
                "cat",
                "/etc/users-secret/MONGODB_CLUSTER_ADMIN_PASSWORD_ESCAPED",
            )
            != expected
        ]
        if pending:
            time.sleep(2)
    assert not pending, f"Updated clusterAdmin password was not projected on: {pending}"

    for i in range(3):
        _check_log_rotation(f"{cluster}-rs0-{i}", tls_enabled=tls_enabled)
    assert _capture_restart_state(cluster) == before, "Password rotation caused a restart"


def _check_log_rotation(
    pod: str, tls_enabled: bool, rotation_config: str = LOGROTATE_CONFIG
) -> str:
    """Force rotation and check the MongoDB log, captured output, and expired files."""
    logger.info(f"Forcing log rotation on {pod}")
    for filename in ("mongod.log", "mongod.full.log"):
        kubectl_bin("exec", pod, "-c", "mongod", "--", "test", "-f", f"{LOG_DIR}/{filename}")

    marker = f"e2e-logrotate-success-{time.time_ns()}"
    _exec_logrotate(
        pod,
        "sh",
        "-c",
        'printf "%s\\n" "$1" >> "$2"',
        "sh",
        marker,
        f"{LOG_DIR}/mongod.full.log",
    )
    old_inode = _exec_logrotate(pod, "stat", "-c", "%i", f"{LOG_DIR}/mongod.log").strip()
    expired_log = f"{LOG_DIR}/mongod.log.e2e-expired"
    _exec_logrotate(pod, "touch", "-t", "200001010000", expired_log)

    _exec_logrotate(
        pod,
        "sh",
        "-c",
        'export PATH="${PATH}:/opt/fluent-bit/bin"; exec "$@"',
        "sh",
        "logrotate",
        "-f",
        "-s",
        LOGROTATE_STATUS,
        rotation_config,
    )

    new_inode = _exec_logrotate(pod, "stat", "-c", "%i", f"{LOG_DIR}/mongod.log").strip()
    assert new_inode != old_inode, f"mongod.log was not rotated on {pod}"
    _exec_logrotate(pod, "grep", "-Fq", marker, f"{LOG_DIR}/mongod.full.log.1")
    logger.info(
        f"Checking marker is absent from mongod.full.log on {pod}; grep exit code 1 is expected"
    )
    with pytest.raises(subprocess.CalledProcessError) as error:
        _exec_logrotate(pod, "grep", "-Fq", marker, f"{LOG_DIR}/mongod.full.log")
    assert error.value.returncode == 1, f"Could not check mongod.full.log on {pod}"
    _exec_logrotate(pod, "test", "!", "-e", expired_log)
    if tls_enabled:
        _check_pem_permissions(pod)
    return marker


def _write_logrotate_file(pod: str, path: str, contents: str) -> None:
    _exec_logrotate(pod, "sh", "-c", 'printf "%s" "$1" > "$2"', "sh", contents, path)


def _write_retention_config(pod: str, path: str) -> None:
    """Copy the shipped hook with a 1 KiB cap, three archives, and a one-day age limit."""
    configuration = _exec_logrotate(pod, "cat", LOGROTATE_CONFIG)
    for original, replacement in (
        ("MAX_FILE_KIB=512000", "MAX_FILE_KIB=1"),
        ("MAX_COUNT=7", "MAX_COUNT=3"),
        ("DAYS=7", "DAYS=1"),
    ):
        assert original in configuration, f"Missing {original} in {LOGROTATE_CONFIG}"
        configuration = configuration.replace(original, replacement)
    _write_logrotate_file(pod, path, configuration)


def _check_archive_retention(pod: str, tls_enabled: bool) -> None:
    """Check age cleanup, count cleanup, size capping, and gzip through postrotate."""
    token = str(time.time_ns())
    rotation_config = f"/tmp/e2e-logrotate-retention-{token}.conf"
    oldest_archive = f"{LOG_DIR}/mongod.log.1900-01-01T00-00-01.{token}"
    existing_archive = f"{LOG_DIR}/mongod.log.9999-01-01T00-00-01.{token}"
    oversized_archive = f"{LOG_DIR}/mongod.log.9999-01-01T00-00-02.{token}"
    expired_archive = f"{LOG_DIR}/mongod.log.9999-01-01T00-00-03.{token}"
    existing_gzip = f"{existing_archive}.gz"
    capped_gzip = f"{oversized_archive}.gz"

    padding_line = "padding log line\n"
    newest_line = f"new-{token}\n"
    oversized_contents = f"old-{token}\n" + padding_line * 200 + newest_line
    existing_contents = f"already-compressed-{token}\n"
    test_files = {
        oldest_archive: f"count-cleanup-{token}\n",
        existing_archive: existing_contents,
        oversized_archive: oversized_contents,
        expired_archive: f"age-cleanup-{token}\n",
    }

    try:
        logger.info("Preparing archives and small retention limits on %s", pod)
        _write_retention_config(pod, rotation_config)
        for path, contents in test_files.items():
            _write_logrotate_file(pod, path, contents)
            assert _exec_logrotate(pod, "cat", path) == contents

        size_before = int(_exec_logrotate(pod, "stat", "-c", "%s", oversized_archive))
        assert size_before > 1024, "The sample must exceed the 1 KiB cap before rotation"
        modification_time_before = _exec_logrotate(pod, "stat", "-c", "%Y", oversized_archive)
        _exec_logrotate(pod, "gzip", existing_archive)
        gzip_inode_before = _exec_logrotate(pod, "stat", "-c", "%i", existing_gzip)

        # The age check must use modification time, even with a future filename.
        # Three days expires under DAYS=1 but survives the old seven-day policy.
        expired_time = time.strftime("%Y%m%d%H%M.%S", time.localtime(time.time() - 3 * 86400))
        _exec_logrotate(pod, "touch", "-t", expired_time, expired_archive)

        logger.info("Forcing rotation through the real postrotate hook on %s", pod)
        _check_log_rotation(pod, tls_enabled=tls_enabled, rotation_config=rotation_config)

        # Keep the final marker and as many whole padding lines as fit in 1 KiB.
        padding_lines_that_fit = (1024 - len(newest_line.encode())) // len(padding_line.encode())
        expected_tail = padding_line * padding_lines_that_fit + newest_line
        actual_tail = _exec_logrotate(pod, "gzip", "-cd", capped_gzip)
        assert actual_tail == expected_tail, (
            f"Capped archive lost its newest complete lines on {pod}"
        )
        assert len(actual_tail.encode()) <= 1024, "Capped contents exceed the 1 KiB limit"
        modification_time_after = _exec_logrotate(pod, "stat", "-c", "%Y", capped_gzip)
        assert modification_time_after == modification_time_before, "Capping changed the log age"

        # Already-compressed archives must keep their contents and inode.
        assert _exec_logrotate(pod, "gzip", "-cd", existing_gzip) == existing_contents
        gzip_inode_after = _exec_logrotate(pod, "stat", "-c", "%i", existing_gzip)
        assert gzip_inode_after == gzip_inode_before, "An existing gzip archive was rewritten"

        # Both age and count cleanup must remove files, not merely compress them.
        removed_files = (
            oldest_archive,
            f"{oldest_archive}.gz",
            expired_archive,
            f"{expired_archive}.gz",
            oversized_archive,
        )
        for removed in removed_files:
            _exec_logrotate(pod, "test", "!", "-e", removed)

        archives = _exec_logrotate(
            pod, "find", LOG_DIR, "-maxdepth", "1", "-type", "f", "-name", "mongod.log.*"
        ).splitlines()
        assert len(archives) == 3, f"Expected three retained archives on {pod}, got {archives}"
        assert all(path.endswith(".gz") for path in archives), archives
    finally:
        cleanup_paths = [rotation_config]
        for path in test_files:
            cleanup_paths.extend([path, f"{path}.gz"])
        _exec_logrotate(pod, "rm", "-f", "--", *cleanup_paths)


def _check_log_rotation_failure(pod: str, tls_enabled: bool) -> None:
    """Report authentication failure while still rotating captured output."""
    logger.info(f"Checking log rotation with an invalid password on {pod}")
    error_log = "/tmp/e2e-logrotate-error"
    failure_config = "/tmp/e2e-logrotate-failure.conf"
    _exec_logrotate(
        pod,
        "sh",
        "-c",
        "mkdir -p /tmp/e2e-logrotate-users && "
        "cp /etc/users-secret/MONGODB_CLUSTER_ADMIN_USER_ESCAPED /tmp/e2e-logrotate-users/ && "
        'printf "%s" e2e-invalid-password '
        "> /tmp/e2e-logrotate-users/MONGODB_CLUSTER_ADMIN_PASSWORD_ESCAPED && "
        'sed "s|/etc/users-secret|/tmp/e2e-logrotate-users|g" "$1" > "$2"',
        "sh",
        LOGROTATE_CONFIG,
        failure_config,
    )
    marker = f"e2e-logrotate-failure-{time.time_ns()}"
    _exec_logrotate(
        pod,
        "sh",
        "-c",
        'printf "%s\\n" "$1" >> "$2"',
        "sh",
        marker,
        f"{LOG_DIR}/mongod.full.log",
    )
    logger.info(
        f"Running logrotate with an invalid password on {pod}; a nonzero exit code is expected"
    )
    with pytest.raises(subprocess.CalledProcessError):
        _exec_logrotate(
            pod,
            "sh",
            "-c",
            'export PATH="${PATH}:/opt/fluent-bit/bin"; '
            'exec logrotate -f -s /tmp/e2e-logrotate.status "$1" > "$2" 2>&1',
            "sh",
            failure_config,
            error_log,
        )
    _exec_logrotate(
        pod, "grep", "-Fq", "ERROR: failed to rotate mongod.log with mongosh", error_log
    )
    _exec_logrotate(pod, "grep", "-Fq", "Authentication failed", error_log)
    _exec_logrotate(pod, "grep", "-Fq", marker, f"{LOG_DIR}/mongod.full.log.1")
    logger.info(
        f"Checking marker is absent from mongod.full.log on {pod}; grep exit code 1 is expected"
    )
    with pytest.raises(subprocess.CalledProcessError) as error:
        _exec_logrotate(pod, "grep", "-Fq", marker, f"{LOG_DIR}/mongod.full.log")
    assert error.value.returncode == 1, f"Could not check mongod.full.log on {pod}"
    if tls_enabled:
        _check_pem_permissions(pod)


def _append_to_mongod_log(pod: str, marker: str) -> None:
    kubectl_bin(
        "exec",
        pod,
        "-c",
        "logs",
        "--",
        "sh",
        "-c",
        'printf "%s\\n" "$1" >> "$2"',
        "sh",
        marker,
        f"{LOG_DIR}/mongod.log",
    )


def _collected_count(pod: str, marker: str) -> int:
    lines = kubectl_bin("exec", pod, "-c", "logs", "--", "cat", f"{LOG_DIR}/mongod.full.log")
    return lines.count(marker)


def _wait_collected(pod: str, marker: str) -> None:
    try:
        retry(
            lambda: _collected_count(pod, marker),
            max_attempts=30,
            delay=2,
            condition=lambda count: count > 0,
        )
    except RuntimeError:
        pytest.fail(f"{marker} did not reach mongod.full.log on {pod}")


def _check_log_position_persists(cluster: str) -> None:
    """A recreated pod continues reading mongod.log where the old one stopped."""
    pod = f"{cluster}-rs0-0"
    before = f"e2e-before-restart-{time.time_ns()}"
    _append_to_mongod_log(pod, before)
    _wait_collected(pod, before)

    logger.info(f"Recreating {pod}")
    kubectl_bin("delete", "pod", pod)
    wait_for_running(f"{cluster}-rs0", 3)

    # Collecting a newer line proves that fluent-bit has read past the old one.
    after = f"e2e-after-restart-{time.time_ns()}"
    _append_to_mongod_log(pod, after)
    _wait_collected(pod, after)

    count = _collected_count(pod, before)
    assert count == 1, f"{before} is {count} times in mongod.full.log on {pod}, expected once"
    stdout = kubectl_bin("logs", pod, "-c", "logs")
    assert after in stdout, f"{after} is not in the logs container output of {pod}"
    assert before not in stdout, f"{pod} sent {before} to stdout again after the restart"


class TestLogCollector:
    """Test log rotation with TLS, then disable TLS on the same cluster."""

    @pytest.mark.dependency()
    def test_create_cluster(self, config: LogCollectorConfig, test_paths: Paths) -> None:
        """Create a cluster with TLS and log collection enabled"""
        apply_cluster(f"{test_paths['test_dir']}/conf/{config.cluster}.yml")
        wait_for_running(f"{config.cluster}-rs0", 3)

    @pytest.mark.dependency(depends=["TestLogCollector::test_create_cluster"])
    def test_tls_rotation(self, config: LogCollectorConfig) -> None:
        """Rotate logs on all replica set pods with TLS enabled"""
        markers = {}
        for i in range(3):
            pod = f"{config.cluster}-rs0-{i}"
            markers[pod] = _check_log_rotation(pod, tls_enabled=True)

        time.sleep(1)
        for pod, marker in markers.items():
            _check_log_rotation(pod, tls_enabled=True)
            older_logs = _exec_logrotate(
                pod, "sh", "-c", 'exec gzip -cd "$1"/mongod.full.log.*.gz', "sh", LOG_DIR
            )
            assert marker in older_logs, f"Rotation marker missing from compressed logs on {pod}"

    @pytest.mark.dependency(depends=["TestLogCollector::test_tls_rotation"])
    def test_tls_archive_retention(self, config: LogCollectorConfig) -> None:
        """Cap and compress archives through postrotate with TLS enabled."""
        _check_archive_retention(f"{config.cluster}-rs0-0", tls_enabled=True)

    @pytest.mark.dependency(depends=["TestLogCollector::test_tls_archive_retention"])
    def test_tls_rotation_failure(self, config: LogCollectorConfig) -> None:
        """Check authentication failure propagates when TLS is enabled"""
        _check_log_rotation_failure(f"{config.cluster}-rs0-0", tls_enabled=True)

    @pytest.mark.dependency(depends=["TestLogCollector::test_tls_rotation_failure"])
    def test_tls_password_rotation(self, config: LogCollectorConfig) -> None:
        """Rotate logs after a password change while TLS is enabled."""
        _check_password_rotation(config.cluster, tls_enabled=True)

    @pytest.mark.dependency(depends=["TestLogCollector::test_tls_password_rotation"])
    def test_disable_tls(self, config: LogCollectorConfig) -> None:
        """Pause, disable TLS, and restart so plaintext checks use the updated pods."""
        cluster = config.cluster
        kubectl_bin("patch", "psmdb", cluster, "--type=merge", "-p", '{"spec":{"pause":true}}')
        wait_for_cluster_state(cluster, "paused")
        kubectl_bin(
            "patch",
            "psmdb",
            cluster,
            "--type=merge",
            "-p",
            '{"spec":{"unsafeFlags":{"tls":true},"tls":{"mode":"disabled"}}}',
        )
        kubectl_bin("patch", "psmdb", cluster, "--type=merge", "-p", '{"spec":{"pause":false}}')
        wait_for_cluster_state(cluster, "ready")
        wait_for_running(f"{cluster}-rs0", 3)

        for i in range(3):
            pod = json.loads(kubectl_bin("get", "pod", f"{cluster}-rs0-{i}", "-o", "json"))
            rotate = next(c for c in pod["spec"]["containers"] if c["name"] == "logrotate")
            env = {item["name"]: item.get("value") for item in rotate["env"]}
            assert env["MONGODB_TLS_ENABLED"] == "false"
            assert "MONGODB_TLS_INSECURE" not in env
            assert all(mount["name"] != "ssl" for mount in rotate["volumeMounts"])

    @pytest.mark.dependency(depends=["TestLogCollector::test_disable_tls"])
    def test_plaintext_rotation(self, config: LogCollectorConfig) -> None:
        """Rotate logs on all replica set pods after disabling TLS"""
        for i in range(3):
            _check_log_rotation(f"{config.cluster}-rs0-{i}", tls_enabled=False)

    @pytest.mark.dependency(depends=["TestLogCollector::test_plaintext_rotation"])
    def test_plaintext_archive_retention(self, config: LogCollectorConfig) -> None:
        """Cap and compress archives through postrotate after disabling TLS."""
        _check_archive_retention(f"{config.cluster}-rs0-0", tls_enabled=False)

    @pytest.mark.dependency(depends=["TestLogCollector::test_plaintext_archive_retention"])
    def test_plaintext_rotation_failure(self, config: LogCollectorConfig) -> None:
        """Check authentication failure propagates after disabling TLS"""
        _check_log_rotation_failure(f"{config.cluster}-rs0-0", tls_enabled=False)

    @pytest.mark.dependency(depends=["TestLogCollector::test_plaintext_rotation_failure"])
    def test_plaintext_password_rotation(self, config: LogCollectorConfig) -> None:
        """Rotate logs after a password change while TLS is disabled."""
        _check_password_rotation(config.cluster, tls_enabled=False)

    @pytest.mark.dependency(depends=["TestLogCollector::test_create_cluster"])
    def test_log_position_persists(self, config: LogCollectorConfig) -> None:
        """Do not collect the same lines again after a pod is recreated"""
        cr_version = kubectl_bin(
            "get", "psmdb", config.cluster, "-o", "jsonpath={.spec.crVersion}"
        ).strip()
        if tuple(int(part) for part in cr_version.split(".")) < (1, 26, 0):
            pytest.skip(f"crVersion {cr_version} keeps log positions in /tmp, needs 1.26.0")
        _check_log_position_persists(config.cluster)
