"""Run the simulated Den harness with a supported platform fact."""

import os
from pathlib import Path
import runpy
import sys
from unittest.mock import patch


if __name__ == "__main__":
    scheduler = Path(os.environ["TEST_EXECUTION"])
    sys.path.insert(0, str(scheduler.parent))
    # The fixture runs shell scripts in place of the native sidecar and Den.
    with patch("verification_plan.host_glibc", return_value="2.39"):
        runpy.run_path(str(scheduler), run_name="__main__")
