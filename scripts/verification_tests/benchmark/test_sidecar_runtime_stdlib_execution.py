"""Offline contracts verifying sidecar_runtime stdlib-only import and benchmark compatibility."""

from __future__ import annotations

from pathlib import Path
import subprocess
import sys
import unittest

ROOT = Path(__file__).resolve().parents[3]
BENCHMARK_DIR = ROOT / "scripts/coordinator-benchmark"


class SidecarRuntimeImportIsolationTests(unittest.TestCase):
    def test_sidecar_session_client_and_probe_free_port_import_without_yaml(self):
        # Run in an isolated child process with a meta_path blocker so shared
        # interpreter state is never mutated.
        script = f"""
import sys

class BlockYaml:
    def find_spec(self, fullname, path, target=None):
        if fullname == "yaml" or fullname.startswith("yaml."):
            raise ModuleNotFoundError("No module named 'yaml'", name="yaml")
        return None

sys.meta_path.insert(0, BlockYaml())
sys.path.insert(0, {str(BENCHMARK_DIR)!r})

from grounding.sidecar_runtime import SidecarRunArtifact, SidecarSessionClient, probe_free_port

assert "yaml" not in sys.modules, "yaml must not be imported"
assert "grounding.friction_probe" not in sys.modules, "friction_probe must not be eagerly imported"
port = probe_free_port()
assert isinstance(port, int) and port > 0
client = SidecarSessionClient(f"http://127.0.0.1:{{port}}", "stub-token")
assert client.base_url.endswith(str(port))
assert "friction_before" in SidecarRunArtifact.__dataclass_fields__
"""
        proc = subprocess.run(
            [sys.executable, "-B", "-c", script],
            cwd=ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_benchmark_callers_exercise_friction_probe_and_artifact_serialization_with_dependencies(self):
        script = f"""
import pathlib, sys, tempfile

sys.path.insert(0, {str(BENCHMARK_DIR)!r})

from grounding.delivery_log import DeliveryLog
from grounding.friction_probe import (
    CounterObservation,
    FrictionSnapshot,
    build_exact_binary_debugger_prefix,
    parse_friction_trace_log,
)
from grounding.sidecar_runtime import (
    SidecarRunArtifact,
    SidecarSessionClient,
)

with tempfile.TemporaryDirectory() as td:
    prefix = build_exact_binary_debugger_prefix(pathlib.Path(td))
    assert isinstance(prefix, list) and len(prefix) > 0
inferior, events = parse_friction_trace_log("PW_GND_OWNED_PID=4242\\n")
assert inferior == 4242 and events == ()

obs = lambda name: CounterObservation(name=name, value=0, status="observed", source="fixture")
snap = FrictionSnapshot(
    repair_attempts=obs("repair_attempts"),
    friction_units=obs("friction_units"),
    host_assembled_closeouts=obs("host_assembled_closeouts"),
    withheld_notes=obs("withheld_notes"),
    breaker_advisories=obs("breaker_advisories"),
)
artifact = SidecarRunArtifact(
    session_id="s1",
    engine_provenance=None,
    raw_pending_requests=(),
    scripted_responses=(),
    delivered_tool_messages=(),
    delivery_log=DeliveryLog(),
    product_records=(),
    product_closeouts=(),
    friction_before=snap,
    friction_after=snap,
)
serialized = artifact.to_dict()
assert serialized["session_id"] == "s1"
assert serialized["friction_before"]["counters"]["repair_attempts"]["value"] == 0
assert SidecarSessionClient is not None
"""
        proc = subprocess.run(
            [sys.executable, "-B", "-c", script],
            cwd=ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
