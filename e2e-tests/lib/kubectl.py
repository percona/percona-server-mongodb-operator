import json
import logging
import os
import re
import subprocess
import time
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from .allure_support import mask, step
from .arch import add_arch_to_manifest, arch, arch_run_overrides

logger = logging.getLogger(__name__)

# keep in sync with KUBECTL_TRANSIENT_ERRORS in e2e-tests/functions
TRANSIENT_ERRORS = re.compile(
    r"ENHANCE_YOUR_CALM|ResourceExhausted|TooManyRequests|TLS handshake timeout"
    r"|etcdserver: request timed out|the server is currently unable to handle the request"
    r"|Unable to connect to the server|connection reset by peer"
)

# keep in sync with recreate_failed_certificates in e2e-tests/functions
CERT_KEY_MISMATCH = "CSR not signed by referenced private key"


def _read_manifest(source: str) -> str | None:
    """Return manifest text for a local file or http(s) URL, else None."""
    if os.path.isfile(source):
        return Path(source).read_text()
    if source.startswith(("http://", "https://")):
        with urllib.request.urlopen(source) as response:
            return str(response.read().decode())
    return None


def _inline_apply_files(args: list[str]) -> tuple[list[str], str]:
    """Read local/remote `-f` manifests, patch with arch scheduling, feed via stdin."""
    new_args: list[str] = []
    manifests: list[str] = []
    i = 0
    while i < len(args):
        arg = args[i]
        if arg in ("-f", "--filename") and i + 1 < len(args):
            filename, step = args[i + 1], 2
        elif arg.startswith(("-f=", "--filename=")):
            filename, step = arg.split("=", 1)[1], 1
        else:
            new_args.append(arg)
            i += 1
            continue

        manifest = None if filename == "-" else _read_manifest(filename)
        if manifest is not None:
            manifests.append(manifest)
        else:
            new_args.extend(args[i : i + step])
        i += step

    if not manifests:
        return args, ""
    new_args.extend(["-f", "-"])
    return new_args, add_arch_to_manifest("\n---\n".join(manifests))


def _apply_arch_scheduling(args: list[str], input_data: str) -> tuple[list[str], str]:
    """Inject arch nodeSelector/tolerations into `apply` and `run` commands."""
    if not args or not arch():
        return args, input_data

    if args[0] == "apply":
        if input_data:
            return args, add_arch_to_manifest(input_data)
        return _inline_apply_files(args)

    if args[0] == "run" and not any(a.split("=", 1)[0] == "--overrides" for a in args):
        override = f"--overrides={arch_run_overrides()}"
        if "--" in args:
            idx = args.index("--")
            return args[:idx] + [override] + args[idx:], input_data
        return args + [override], input_data

    return args, input_data


def kubectl_bin(
    *args: str, check: bool = True, input_data: str = "", return_stderr: bool = False
) -> str:
    """Execute kubectl command"""
    arg_list, input_data = _apply_arch_scheduling(list(args), input_data)
    cmd = ["kubectl"] + arg_list
    logger.debug(mask(" ".join(map(str, cmd))))
    for attempt in range(10):
        result = subprocess.run(cmd, capture_output=True, text=True, input=input_data, check=False)
        if result.returncode == 0 or attempt == 9 or not TRANSIENT_ERRORS.search(result.stderr):
            break
        delay = min(5 * (attempt + 1), 30)
        logger.warning(
            "kubectl transient error, retrying in %ds: %s", delay, result.stderr.strip()
        )
        time.sleep(delay)

    if result.stderr:
        log = logger.warning if check else logger.debug
        log("kubectl error: %s", result.stderr.strip())

    if check and result.returncode != 0:
        raise subprocess.CalledProcessError(
            result.returncode, [mask(c) for c in cmd], output=result.stdout, stderr=result.stderr
        )

    if result.returncode != 0 and return_stderr and not result.stdout:
        return result.stderr

    return result.stdout


# Container waiting reasons that do not fix themselves. A wait fails once one of them has
# lasted FATAL_GRACE seconds, instead of running into its full timeout. The grace period
# covers short-lived cases such as a registry rate limit or a secret created a bit later.
FATAL_WAIT_REASONS = frozenset(
    {
        "ErrImagePull",
        "ImagePullBackOff",
        "InvalidImageName",
        "CreateContainerConfigError",
        "CreateContainerError",
    }
)
FATAL_GRACE = 120
PROBLEM_CHECK_INTERVAL = 10


@dataclass(frozen=True)
class Problem:
    """What a wait found wrong with the resource. `fatal` means it will not recover."""

    detail: str
    fatal: bool = False


# A failed or empty read of the resource. The wait skips it and keeps the grace timer.
UNKNOWN_PROBLEM = Problem("status unknown")


def _wait_for(
    what: str,
    resource: list[str],
    jsonpath: str,
    expected: str,
    timeout: int,
    find_problem: Callable[[], Problem | None] | None = None,
    every_10s: Callable[[], None] | None = None,
) -> None:
    """Poll `kubectl get` until the jsonpath value equals `expected`.

    Raises TimeoutError after `timeout` seconds, or RuntimeError once `find_problem`
    has reported a fatal problem for FATAL_GRACE seconds. Both errors carry the last
    status and the last problem seen. `every_10s`, when set, runs every 10 polls.
    """
    logger.info(f"Waiting for {what} to be ready...")
    start = time.monotonic()
    deadline = start + timeout
    status = ""
    problem: Problem | None = None
    fatal_since: float | None = None
    next_check = start + PROBLEM_CHECK_INTERVAL
    attempt = 0
    while time.monotonic() < deadline:
        status = kubectl_bin(
            "get", *resource, "-o", f"jsonpath={jsonpath}", check=False, return_stderr=True
        ).strip("'\n ")
        if status == expected:
            logger.info(f"{what} is ready")
            return
        now = time.monotonic()
        if find_problem and now >= next_check:
            next_check = now + PROBLEM_CHECK_INTERVAL
            found = find_problem()
            if found is not UNKNOWN_PROBLEM:
                problem = found
                if problem and problem.fatal:
                    fatal_since = fatal_since or now
                    if now - fatal_since >= FATAL_GRACE:
                        raise RuntimeError(
                            f"{what} cannot become ready, stopped after {now - start:.0f}s: "
                            f"{problem.detail}. Last status: {status or 'unknown'}"
                        )
                else:
                    fatal_since = None
        attempt += 1
        if every_10s and attempt % 10 == 0:
            every_10s()
        time.sleep(1)

    detail = f". Last problem: {problem.detail}" if problem else ""
    raise TimeoutError(
        f"Timeout waiting for {what} to be ready after {timeout}s. "
        f"Last status: {status or 'unknown'}{detail}"
    )


def _pod_problem(pod_name: str) -> Problem | None:
    """Report the containers of a pod that are waiting, and whether any reason is fatal."""
    out = kubectl_bin("get", "pod", pod_name, "-o", "json", check=False)
    try:
        status = json.loads(out).get("status", {})
    except json.JSONDecodeError:
        return UNKNOWN_PROBLEM
    waiting = []
    fatal = False
    for container in status.get("initContainerStatuses", []) + status.get("containerStatuses", []):
        state = container.get("state", {}).get("waiting")
        if not state or state.get("reason") in (None, "PodInitializing", "ContainerCreating"):
            continue
        reason = state["reason"]
        fatal = fatal or reason in FATAL_WAIT_REASONS
        message = state.get("message", "")
        waiting.append(f"{container.get('name')}: {reason}" + (f" ({message})" if message else ""))
    if not waiting:
        return None
    return Problem("; ".join(waiting), fatal)


def recreate_failed_certificates() -> None:
    """Delete Certificates that hit cert-manager's private key race so the operator recreates them.

    cert-manager can generate two private keys for one Certificate ("CSR not signed by
    referenced private key") and then back off for up to an hour. Tests of certificate
    issuance set CERT_RACE_WORKAROUND=0 so an operator bug fails them.
    """
    if os.environ.get("CERT_RACE_WORKAROUND", "1") == "0":
        return
    out = kubectl_bin("get", "certificate", "-o", "json", check=False)
    if not out.strip():
        return
    for cert in json.loads(out).get("items", []):
        if not any(
            owner.get("kind") == "PerconaServerMongoDB"
            and owner.get("apiVersion", "").startswith("psmdb.percona.com/")
            for owner in cert.get("metadata", {}).get("ownerReferences", [])
        ):
            continue
        for cond in cert.get("status", {}).get("conditions", []):
            message = cond.get("message", "")
            if cond["type"] == "Issuing" and CERT_KEY_MISMATCH in message:
                name = cert["metadata"]["name"]
                logger.warning(f"Certificate {name} failed to issue, recreating it: {message}")
                kubectl_bin("delete", "certificate", name, "--ignore-not-found")


@step("Wait for pod {pod_name} to be ready")
def wait_pod(pod_name: str, timeout: int = 360) -> None:
    """Wait for pod to be ready. Fails early when a container cannot start."""
    _wait_for(
        f"pod/{pod_name}",
        ["pod", pod_name],
        "{.status.phase} {.status.conditions[?(@.type=='Ready')].status}",
        "Running True",
        timeout,
        find_problem=lambda: _pod_problem(pod_name),
        every_10s=recreate_failed_certificates,
    )


@step("Wait for cluster {cluster_name} to be ready")
def _wait_cluster_ready(cluster_name: str, timeout: int) -> None:
    _wait_for(
        f"cluster {cluster_name}", ["psmdb", cluster_name], "{.status.state}", "ready", timeout
    )


def _replset_field(cluster_name: str, rs_name: str, path: str) -> str:
    """Read a field of a replset from the PSMDB spec, '' when unavailable."""
    jsonpath = f'{{.spec.replsets[?(@.name=="{rs_name}")].{path}}}'
    return kubectl_bin(
        "get", "psmdb", cluster_name, "-o", f"jsonpath={jsonpath}", check=False
    ).strip()


def _side_role_size(cluster_name: str, rs_name: str, block: str, instance: str) -> int:
    """Members of a side role, declared in its own block or as a reserved instance."""
    if _replset_field(cluster_name, rs_name, f"{block}.enabled") == "true":
        size = _replset_field(cluster_name, rs_name, f"{block}.size")
    else:
        path = f'instances[?(@.name=="{instance}")].replicas'
        size = _replset_field(cluster_name, rs_name, path)
    return int(size or 0)


@step("Wait for {expected_pods} pods of {cluster_name} to be running")
def wait_for_running(
    cluster_name: str, expected_pods: int, check_cluster_readyness: bool = True, timeout: int = 600
) -> None:
    """Wait for all pods of a replset to be ready.

    expected_pods counts the mongod pods. The arbiter, non-voting and hidden pods are read
    from the CR and waited for too.
    """
    rs_name = cluster_name.split("-")[-1]
    psmdb = cluster_name.removesuffix(f"-{rs_name}")

    for i in range(expected_pods):
        wait_pod(f"{cluster_name}-{i}")

    for suffix, block, instance in (
        ("arbiter", "arbiter", "arbiter"),
        ("nv", "nonvoting", "nonVoting"),
        ("hidden", "hidden", "hidden"),
    ):
        for i in range(_side_role_size(psmdb, rs_name, block, instance)):
            wait_pod(f"{cluster_name}-{suffix}-{i}")

    time.sleep(10)
    if check_cluster_readyness:
        _wait_cluster_ready(psmdb, timeout)


def wait_deployment_ready(name: str, expected_replicas: int, timeout: int = 300) -> None:
    """Wait for a Deployment to report the expected number of ready replicas."""
    _wait_for(
        f"deployment/{name} readyReplicas={expected_replicas}",
        ["deployment", name],
        "{.status.readyReplicas}",
        str(expected_replicas),
        timeout,
    )


def cr_state(kind: str, name: str) -> str:
    """Read .status.state of a CR, '' when unavailable."""
    return kubectl_bin("get", kind, name, "-o", "jsonpath={.status.state}", check=False).strip()


@step("Wait for {kind}/{name} to be {expected}")
def wait_cr_state(
    kind: str,
    name: str,
    expected: str,
    timeout: int = 600,
    fail_states: tuple[str, ...] = ("error",),
) -> None:
    """Wait for a CR to reach .status.state, failing fast on a terminal state."""
    logger.info(f"Waiting for {kind}/{name} state={expected}")
    deadline = time.time() + timeout
    state = ""
    while time.time() < deadline:
        state = cr_state(kind, name)
        if state == expected:
            logger.info(f"{kind}/{name} reached state={expected}")
            return
        if state in fail_states:
            error = kubectl_bin(
                "get", kind, name, "-o", "jsonpath={.status.error}", check=False
            ).strip()
            raise AssertionError(f"{kind}/{name} is in state={state}: {error or 'no error set'}")
        time.sleep(2)

    raise TimeoutError(
        f"Timeout waiting for {kind}/{name} state={expected}. Last state: {state or 'unknown'}"
    )


def assert_cr_state_stable(kind: str, name: str, expected: str, duration: int = 30) -> None:
    """Assert a CR stays in .status.state for the whole duration."""
    logger.info(f"Asserting {kind}/{name} stays in state={expected} for {duration}s")
    deadline = time.time() + duration
    while time.time() < deadline:
        state = cr_state(kind, name)
        assert state == expected, (
            f"{kind}/{name} transitioned to state={state or 'unknown'}, expected {expected}"
        )
        time.sleep(5)


def event_reasons(name: str) -> list[str]:
    """Reasons of all events recorded for an object."""
    out = kubectl_bin(
        "get",
        "events",
        "--field-selector",
        f"involvedObject.name={name}",
        "-o",
        "jsonpath={.items[*].reason}",
        check=False,
    )
    return out.split()


def label_test_namespace(namespace: str) -> None:
    """Label a namespace with E2E_NAMESPACE_OWNER, which the CI runner sets when tests share a
    cluster, so the runner can delete every namespace the test created, whatever its name."""
    owner = os.environ.get("E2E_NAMESPACE_OWNER")
    if owner:
        kubectl_bin(
            "label", "namespace", namespace, f"e2e.percona.com/owner={owner}", "--overwrite"
        )


def resource_exists(kind: str, name: str) -> bool:
    return bool(
        kubectl_bin("get", kind, name, "-o", "name", "--ignore-not-found", check=False).strip()
    )


@step("Wait for {resource} to be deleted")
def wait_for_delete(resource: str, timeout: int = 180) -> None:
    """Wait for a specific resource to be deleted"""
    logger.info(f"Waiting for {resource} to be deleted")
    time.sleep(1)
    try:
        kubectl_bin("wait", "--for=delete", resource, f"--timeout={timeout}s")
    except subprocess.CalledProcessError as e:
        raise TimeoutError(f"Resource {resource} was not deleted within {timeout}s") from e
    logger.info(f"{resource} was deleted")


@step("Wait for certificate {cert_name} to be ready")
def wait_certificate(cert_name: str, timeout: int = 600) -> None:
    """Wait for a cert-manager Certificate to be ready, also while it does not exist yet."""
    deadline = time.time() + timeout
    while (remaining := int(deadline - time.time())) > 0:
        try:
            kubectl_bin(
                "wait",
                "--for=condition=Ready",
                f"certificate/{cert_name}",
                f"--timeout={min(60, remaining)}s",
            )
            return
        except subprocess.CalledProcessError:
            time.sleep(1)
    conditions = kubectl_bin(
        "get", f"certificate/{cert_name}", "-o", "jsonpath={.status.conditions}", check=False
    )
    raise TimeoutError(
        f"Certificate {cert_name} not ready within {timeout}s, conditions: {conditions}"
    )


def sts_generation(sts: str) -> int:
    """Return the metadata.generation of a StatefulSet."""
    return int(kubectl_bin("get", "statefulset", sts, "-o", "jsonpath={.metadata.generation}"))


@step("Wait for statefulset {sts} to roll out")
def wait_for_sts_rollout(sts: str, min_generation: int = 0, timeout: int = 600) -> None:
    """Wait until every pod of the StatefulSet runs its template, at min_generation or later.

    Works with the OnDelete update strategy, where `kubectl rollout status` does not.
    """
    deadline = time.monotonic() + timeout
    status: dict[str, Any] = {}
    while time.monotonic() < deadline:
        data = json.loads(kubectl_bin("get", "statefulset", sts, "-o", "json"))
        status = data.get("status", {})
        replicas = data["spec"]["replicas"]
        generation = data["metadata"]["generation"]
        if (
            generation >= min_generation
            and status.get("observedGeneration") == generation
            and status.get("updatedReplicas") == replicas
            and status.get("readyReplicas") == replicas
        ):
            return
        time.sleep(5)
    raise TimeoutError(
        f"statefulset/{sts} did not roll out to generation {min_generation} in {timeout}s, "
        f"status: {status}"
    )


@step("Wait for cluster {cluster_name} to apply its last change")
def wait_cluster_observed(cluster_name: str, timeout: int = 600) -> None:
    """Wait until the operator has reconciled the current PSMDB spec and the cluster is ready."""
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        last = kubectl_bin(
            "get",
            "psmdb",
            cluster_name,
            "-o",
            "jsonpath={.metadata.generation} {.status.observedGeneration} {.status.state}",
        ).strip()
        generation, _, rest = last.partition(" ")
        observed, _, state = rest.partition(" ")
        if generation == observed and state == "ready":
            return
        time.sleep(5)
    raise TimeoutError(
        f"psmdb/{cluster_name} did not reconcile its spec in {timeout}s "
        f"(generation, observedGeneration, state): {last}"
    )


@step("Wait for cluster {cluster_name} to be {target_state}")
def wait_for_cluster_state(cluster_name: str, target_state: str, timeout: int = 1500) -> None:
    """Wait for psmdb cluster to reach a specific state (e.g. 'ready', 'paused')."""
    _wait_for(
        f"cluster {cluster_name} state={target_state}",
        ["psmdb", cluster_name],
        "{.status.state}",
        target_state,
        timeout,
    )


@step("Wait for cluster {cluster_name} to settle")
def wait_cluster_consistency(cluster_name: str, timeout: int = 180) -> None:
    """Wait for the PSMDB cluster status to settle back to ready."""
    time.sleep(5)  # give the operator time to leave the "ready" state first
    _wait_cluster_ready(cluster_name, timeout)


def clean_all_namespaces() -> None:
    """Delete all namespaces except system ones."""
    try:
        logger.info("Cleaning up all old namespaces")
        result = kubectl_bin(
            "get",
            "ns",
            "-o",
            "jsonpath={range .items[*]}{.metadata.name} {.status.phase}{'\\n'}{end}",
        )
        excluded = [
            "kube-",
            "default",
            "psmdb-operator",
            "openshift",
            "gke-",
            "gmp-",
            "cattle-",
            "fleet-",
            "cluster-fleet-",
            "local",
            "longhorn-",
            "metallb-",
            "p-",
        ]

        if os.environ.get("RANCHER") == "1":
            excluded.append("cert-manager")
        namespaces = [
            parts[0]
            for line in result.strip().splitlines()
            if (parts := line.split())
            and len(parts) == 2
            and not any(parts[0].startswith(ex) for ex in excluded)
            and parts[1] != "Terminating"
        ]

        if namespaces:
            kubectl_bin("delete", "ns", "--wait=false", *namespaces)
    except subprocess.CalledProcessError:
        logger.error("Failed to clean namespaces")


def get_k8s_versions() -> tuple[str, str]:
    """Get Kubernetes git version and semantic version."""
    out = json.loads(kubectl_bin("version", "-o", "json"))["serverVersion"]
    kube_version = re.sub(r"[^0-9.]+", "", f"{out['major']}.{out['minor']}")
    return out["gitVersion"], kube_version


def detect_platform() -> str:
    """Detect the Kubernetes platform.

    Returns one of: openshift, eks, gke, aks, kind, minikube, rancher, unknown.
    """
    if kubectl_bin(
        "api-resources", "--api-group=project.openshift.io", "-o", "name", check=False
    ).strip():
        return "openshift"

    labels = kubectl_bin("get", "nodes", "-o", "jsonpath={.items[0].metadata.labels}", check=False)
    for needle, name in (
        ("eksctl.io", "eks"),
        ("cloud.google.com/gke", "gke"),
        ("kubernetes.azure.com", "aks"),
        ("minikube.k8s.io", "minikube"),
    ):
        if needle in labels:
            return name

    provider_id = kubectl_bin(
        "get", "nodes", "-o", "jsonpath={.items[0].spec.providerID}", check=False
    ).lower()
    for needle, name in (("kind://", "kind"), ("rke2", "rancher")):
        if needle in provider_id:
            return name

    return "unknown"


def detect_arch() -> str:
    """Detect target arch for scheduling: 'arm64' on arm64-only clusters, else ''."""
    arches = kubectl_bin(
        "get",
        "nodes",
        "-o",
        r'jsonpath={range .items[*]}{.metadata.labels.kubernetes\.io/arch}{"\n"}{end}',
        check=False,
    )
    unique = {a for a in arches.split() if a}
    return "arm64" if unique == {"arm64"} else ""


def schedulable_nodes(nodes: list[dict[str, Any]]) -> list[str]:
    """Names of the nodes (items of `kubectl get nodes -o json`) that take ordinary pods.

    A node is left out when it is cordoned or has a NoSchedule or NoExecute taint, as
    control-plane nodes have (node-role.kubernetes.io/master or control-plane).
    """
    return [
        node["metadata"]["name"]
        for node in nodes
        if not node.get("spec", {}).get("unschedulable")
        and not any(
            taint.get("effect") in ("NoSchedule", "NoExecute")
            for taint in node.get("spec", {}).get("taints") or []
        )
    ]
