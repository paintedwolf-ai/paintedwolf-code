"""Populate obsolete files and observe the public outputs of a disposable installation."""

import io
import json
from pathlib import PurePosixPath
import urllib.request
from uuid import uuid4
from zipfile import ZipFile


FILES = ("api.token", "host-identity.pem", "mcp.yaml")


def tree_contents(root):
    return {p.relative_to(root).as_posix(): p.read_bytes() for p in root.rglob("*") if p.is_file()}


def excludes_overlays(files, markers):
    return all(PurePosixPath(name).name not in FILES and not any(m in data for m in markers)
               for name, data in files.items())


def legacy_outputs(app, profile, project, transfer):
    public = ("public-file-exclusion-" + uuid4().hex).encode()
    markers = [("historical-" + uuid4().hex).encode() for _ in FILES]
    for root in (profile, profile / "config"):
        for name, marker in zip(FILES, markers):
            with (root / name).open("xb") as f:
                f.write(b"# " + marker + b"\n")
        (root / "capture-history.log").write_bytes(public)
    request = urllib.request.Request(app.url + f"/v1/projects/{project}/attachments?filename=note.txt&mime=text/plain",
        data=public, headers={"Content-Type": "application/octet-stream", "Authorization": "Bearer " + app.token})
    with urllib.request.urlopen(request, timeout=20) as response:
        attached = json.load(response)
    files = {}
    for root in (profile, profile / "config"):
        files.update(tree_contents(root / "projects" / project))
    with ZipFile(io.BytesIO(transfer(app, "/v1/diagnostics/export"))) as archive:
        diagnostics = {name: archive.read(name) for name in archive.namelist()}
    facts = {"legacy_files_present": all(m in (profile / "config" / n).read_bytes() for n, m in zip(FILES, markers)),
             "diagnostics_marker": diagnostics.get("logs/capture-history.log", b"").strip() == public,
             "diagnostics_excluded": excludes_overlays(diagnostics, markers),
             "host_attachment_written": attached.get("bytes") == len(public) and any(public in v for v in files.values()),
             "host_data_excluded": excludes_overlays(files, markers)}
    return markers, facts
