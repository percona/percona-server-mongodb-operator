"""A client that keeps writing while the operator changes the cluster.

The loop runs inside the client pod in one mongosh session, so it sees elections the way an
application does. It logs every acknowledged write, which lets a test prove that none of them
was lost and how long writes were blocked.
"""

import logging
from dataclasses import dataclass
from itertools import pairwise

from .instances import wait_until
from .kubectl import kubectl_bin
from .members import Replset

logger = logging.getLogger(__name__)

_LOG = "/tmp/writer.log"

# One long read through kubectl exec can be cut off, so the log is read in parts of this size.
_READ_BYTES = 8192

# Stops by itself, so a failed test leaves no writer behind when namespaces are kept.
_MAX_MINUTES = 40

_SCRIPT = f"""
const coll = db.getSiblingDB('myApp').getCollection('writer');
const deadline = Date.now() + {_MAX_MINUTES} * 60 * 1000;
let id = 0;
while (Date.now() < deadline) {{
  id += 1;
  try {{
    coll.insertOne({{ _id: id }}, {{ writeConcern: {{ w: 'majority', wtimeout: 10000 }} }});
    print('ack ' + id + ' ' + Date.now());
  }} catch (e) {{
    print('err ' + id + ' ' + Date.now() + ' ' + String(e.message).split('\\n')[0]);
  }}
  sleep(200);
}}
"""


@dataclass(frozen=True)
class WriterLog:
    acked: list[tuple[int, int]]  # _id and time in milliseconds
    errors: list[str]

    @property
    def ids(self) -> list[int]:
        return [doc_id for doc_id, _ in self.acked]

    def longest_pause(self, after_id: int = 0) -> float:
        """Longest time in seconds between two acknowledged writes, from after_id on."""
        times = [at for doc_id, at in self.acked if doc_id >= after_id]
        return max((b - a for a, b in pairwise(times)), default=0) / 1000


class ContinuousWriter:
    """Writes to the `writer` collection, w:majority, about five times a second."""

    collection = "writer"

    def __init__(self, replset: Replset) -> None:
        self.replset = replset
        self._log = ""

    def _exec(self, *command: str, input_data: str = "") -> str:
        stdin = ["-i"] if input_data else []
        return kubectl_bin(
            "exec", *stdin, self.replset.client.client, "--", *command, input_data=input_data
        )

    def _read_log(self) -> str:
        """Complete lines of the log. Only the part added since the last call is fetched."""
        while True:
            # tail and head count bytes, not characters.
            start = len(self._log.encode()) + 1
            part = self._exec("sh", "-c", f"tail -c +{start} {_LOG} | head -c {_READ_BYTES}")
            self._log += part
            if len(part.encode()) < _READ_BYTES:
                return self._log[: self._log.rfind("\n") + 1]

    def start(self) -> None:
        uri = (
            f"mongodb+srv://{self.replset.uri()}.svc.cluster.local/admin"
            f"?ssl=false&replicaSet={self.replset.rs}"
        )
        self._exec("sh", "-c", "cat > /tmp/writer.js", input_data=_SCRIPT)
        self._exec(
            "sh",
            "-c",
            f'HOME=/tmp mongosh "$1" --quiet --file /tmp/writer.js > {_LOG} 2>&1 < /dev/null &',
            "writer",
            uri,
        )
        self.wait_for_writes()

    def read(self) -> WriterLog:
        acked, errors = [], []
        for line in self._read_log().splitlines():
            kind, _, rest = line.partition(" ")
            fields = rest.split()
            if kind == "ack" and len(fields) == 2:
                acked.append((int(fields[0]), int(fields[1])))
            elif line.strip() and kind != "ack":
                errors.append(line)
        return WriterLog(acked, errors)

    def last_id(self) -> int:
        log = self.read()
        assert log.acked, f"the writer has no acknowledged write: {log.errors[-5:]}"
        return log.ids[-1]

    def wait_for_writes(self, count: int = 10, timeout: int = 120) -> None:
        """Wait for new acknowledged writes, which proves the cluster takes writes now."""
        start = self.read()
        goal = len(start.acked) + count

        def written() -> bool:
            log = self.read()
            logger.info(
                f"writer: {len(log.acked)} acknowledged, {len(log.errors)} failed, "
                f"last error: {log.errors[-1] if log.errors else 'none'}"
            )
            return len(log.acked) >= goal

        wait_until(f"{count} new acknowledged writes", written, timeout=timeout)

    def check_no_write_lost(self) -> None:
        """Assert every data member holds every write acknowledged so far."""
        log = self.read()
        logger.info(f"writer: {len(log.acked)} acknowledged, {len(log.errors)} failed")
        self.replset.check_ids(log.ids, self.replset.data_pods(), self.collection)
