"""cert-manager helpers shared by the TLS tests: the cmctl pod and certificate renewal."""

import logging
import time
from pathlib import Path

import yaml

from .kubectl import kubectl_bin, wait_certificate

logger = logging.getLogger(__name__)


def deploy_cmctl(src_dir: str, conf_dir: str) -> None:
    """Deploy the cmctl pod with RBAC that includes certificates/status access."""
    rbac_path = Path(src_dir) / "deploy" / "rbac.yaml"
    raw = rbac_path.read_text().replace("percona-server-mongodb-operator", "cmctl")

    docs = list(yaml.safe_load_all(raw))
    for doc in docs:
        if not doc:
            continue
        for rule in doc.get("rules", []):
            if "cert-manager.io" in rule.get("apiGroups", []):
                resources = rule.get("resources", [])
                if "certificates/status" not in resources:
                    resources.append("certificates/status")

    combined = "\n---\n".join(yaml.dump(d) for d in docs if d)
    kubectl_bin("apply", "-f", "-", input_data=combined)
    kubectl_bin("apply", "-f", f"{conf_dir}/cmctl.yml")


def _certificate_revision(cert_name: str) -> int:
    return int(
        kubectl_bin("get", "certificate", cert_name, "-o", "jsonpath={.status.revision}").strip()
        or 0
    )


def renew_certificate(cert_name: str, timeout: int = 60) -> None:
    """Renew a cert-manager certificate with cmctl and wait for its next revision."""
    wait_certificate(cert_name)
    logger.info(f"Renewing certificate {cert_name}")

    pod_name = kubectl_bin(
        "get", "pods", "--selector=name=cmctl", "-o", "jsonpath={.items[].metadata.name}"
    ).strip()
    revision = _certificate_revision(cert_name)

    kubectl_bin("exec", pod_name, "--", "/tmp/cmctl", "renew", cert_name)

    expected = revision + 1
    deadline = time.monotonic() + timeout
    current = revision
    while time.monotonic() < deadline:
        current = _certificate_revision(cert_name)
        if current >= expected:
            return
        time.sleep(1)
    raise TimeoutError(
        f"Certificate {cert_name} revision is {current} after {timeout}s, expected {expected} or later"
    )
