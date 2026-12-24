import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ[{{ workspace_operand.Namespace }}]) / {{ workspace_operand.Basename }}) as db: