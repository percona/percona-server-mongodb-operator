"""Read what the operator logged about one cluster after a given moment."""

import json
import os
from dataclasses import dataclass
from typing import Any

from .kubectl import kubectl_bin
from .operator import get_operator_pod


@dataclass(frozen=True)
class LogLine:
    text: str
    fields: dict[str, Any]


def _logs(*args: str) -> list[str]:
    operator_ns = os.environ.get("OPERATOR_NS")
    ns_flag = ["-n", operator_ns] if operator_ns else []
    return kubectl_bin("logs", get_operator_pod(), *ns_flag, "--timestamps", *args).splitlines()


def _sort_key(timestamp: str) -> tuple[str, str]:
    """RFC 3339 with a fraction of any length: pad it so the strings compare as times."""
    seconds, _, fraction = timestamp.rstrip("Z").partition(".")
    return seconds, fraction.ljust(9, "0")


def log_position() -> str:
    """The end of the operator log. It is a timestamp from the log itself, so the clock of the
    machine that runs the test does not matter."""
    lines = _logs("--tail=1")
    assert lines, "the operator log is empty"
    return lines[-1].split(" ", 1)[0]


def lines_since(position: str, cluster: str) -> list[LogLine]:
    """Lines logged after the position while the operator reconciled this cluster."""
    found = []
    for line in _logs(f"--since-time={position}"):
        timestamp, _, text = line.partition(" ")
        if _sort_key(timestamp) <= _sort_key(position) or "{" not in text:
            continue
        # Both log formats end with the fields as a JSON object.
        try:
            fields = json.loads(text[text.index("{") :])
        except json.JSONDecodeError:
            continue
        if fields.get("name") == cluster:
            found.append(LogLine(text, fields))
    return found
