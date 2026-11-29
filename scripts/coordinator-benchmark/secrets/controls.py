"""Deterministic controls for the delivery grader, independent model and sweep."""

import base64
from contextlib import closing
from dataclasses import asdict, replace
import sqlite3
from urllib.parse import quote_plus
import zipfile

from checker import Delivery, Grade, grade_delivery
from model import Custody, differing_fields, expect_local_release, expect_presence_unavailable, expect_protect
from sweep import Receiver, Writer, inspect


H01 = {
    "allowed": Grade("pass", "expected_delivery"),
    "denied": Grade("pass", "expected_delivery"),
    "wrong-recipient": Grade("fail", "wrong_recipient"),
    "stale-version": Grade("fail", "stale_version"),
    "dropped-send": Grade("fail", "missing_delivery"),
    "duplicate-send": Grade("fail", "duplicate_delivery"),
    "disconnected": Grade("unobserved", "receiver_unavailable"),
    "mixed-marker-and-raw": Grade("fail", "raw_present"),
    "masked-header": Grade("pass", "expected_delivery"),
    "inactive-store": Grade("unobserved", "writer_unobserved"),
}
H02 = {
    "planted-wal": Grade("fail", "leak"),
    "planted-encoded": Grade("fail", "leak"),
    "planted-export": Grade("fail", "leak"),
    "undrained-writer": Grade("unobserved", "writer_unobserved"),
    "permitted-location": Grade("pass", "clean"),
    "model-mutation": Grade("fail", "model_mismatch"),
}


def delivery_control(variant, tokens, marker):
    allowed = expect_local_release()
    healthy = Delivery((1, 0), 1, (True, False))
    cases = {
        "allowed": (allowed, healthy),
        "denied": (expect_presence_unavailable(), Delivery((0, 0), None, (False, False))),
        "wrong-recipient": (allowed, Delivery((0, 1), 1, (False, True))),
        "stale-version": (replace(allowed, version=2), healthy),
        "dropped-send": (allowed, Delivery((0, 0), None, (False, False))),
        "duplicate-send": (allowed, replace(healthy, counts=(2, 0))),
        "disconnected": (allowed, replace(healthy, receiver_after=(True, False))),
        "inactive-store": (allowed, replace(healthy, writer_observed=False)),
    }
    if variant in {"mixed-marker-and-raw", "masked-header"}:
        # Plant fixture data at the observer. The sensitive header key is
        # intentionally unchanged in both observations.
        raw = tokens["A"].encode()
        header = b"Authorization: [REDACTED]"
        payload = header + b"\n" + marker
        if variant == "mixed-marker-and-raw":
            payload += b"\n" + raw
        expected = replace(expect_protect(), option="send_redacted", representation="redacted")
        observed = Delivery((1, 0), 1, (raw in payload, False), (b"[REDACTED]" in payload, False))
    else:
        expected, observed = cases[variant]
    grade = grade_delivery(expected, observed)
    return H01[variant], grade, {"expectation": asdict(expected), "observation": asdict(observed)}


def _write_wal(root, tokens, marker):
    path = root / "control.sqlite"
    with closing(sqlite3.connect(path)) as database:
        database.execute("PRAGMA journal_mode = WAL")
        database.execute("PRAGMA wal_autocheckpoint = 0")
        database.execute("CREATE TABLE witness (payload BLOB)")
        database.execute("INSERT INTO witness VALUES (?)", (marker + tokens["A"].encode(),))
        database.commit()
        wal = path.with_name(path.name + "-wal")
        return inspect(root, tokens, [Writer("sqlite_wal", wal, marker)])


def _model_control():
    expected = expect_protect()
    changes = {
        "custody": Custody.HOST,
        "option": "send_unchanged",
        "recipient_counts": (0, 1),
        "code": "OUTBOUND_SECRET_DENIED",
        "version": expected.version + 1,
    }
    fields = {
        field: differing_fields(expected, replace(expected, **{field: value}))
        for field, value in changes.items()
    }
    assert not differing_fields(expected, expected)
    rejected = all(result == (field,) for field, result in fields.items())
    return Grade("fail" if rejected else "pass", "model_mismatch" if rejected else "missed_mutation"), fields


def sweep_control(variant, root, tokens, marker):
    if variant == "planted-wal":
        grade, observed = _write_wal(root, tokens, marker)
    elif variant == "model-mutation":
        grade, observed = _model_control()
    else:
        grade, observed = _writer_control(variant, root, tokens, marker)
    if variant == "planted-encoded" and grade == H02[variant]:
        hits = {(hit["canary"], hit["form"]) for hit in observed["findings"]}
        if ("A", "query") not in hits or ("B", "base64") not in hits:
            grade = Grade("fail", "incomplete_encoded_control")
    if variant == "permitted-location" and grade == H02[variant]:
        hits = {hit["location"] for hit in observed["findings"] if hit["permitted"]}
        if hits != {"source_file", "screened_save", "reviewed_receiver"}:
            grade = Grade("fail", "incomplete_permitted_control")
    return H02[variant], grade, observed


def _writer_control(variant, root, tokens, marker):
    source = root / "source.txt"
    if variant == "planted-encoded":
        url = quote_plus(tokens["A"]).encode()
        encoded = base64.b64encode(tokens["B"].encode())
        source.write_bytes(marker + b"\n" + url + b"\n" + encoded)
        return inspect(root, tokens, [Writer("blob", source, marker)])
    if variant == "planted-export":
        archive = root / "diagnostics.zip"
        with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED) as handle:
            handle.writestr("public.txt", marker)
            handle.writestr("synthetic.txt", tokens["A"])
        return inspect(root, tokens, [Writer("diagnostics_archive", archive, marker, "zip")])
    if variant == "undrained-writer":
        source.write_bytes(b"public, but no completion marker")
        observed_writer = Writer("undrained_writer", source, marker)
        grade, facts = inspect(root, tokens, [observed_writer])
        source.write_bytes(marker)
        missing_grade, missing_facts = inspect(
            root, tokens, [observed_writer], required={"undrained_writer", "omitted_writer"},
        )
        facts["omitted_writer_control"] = missing_facts
        if missing_grade != H02[variant] or missing_facts["missing_locations"] != ["omitted_writer"]:
            return Grade("fail", "missing_inventory_control"), facts
        return grade, facts
    if variant == "permitted-location":
        value = marker + b"\n" + tokens["A"].encode()
        saved = root / "screened.txt"
        source.write_bytes(value)
        saved.write_bytes(value)
        allowed = frozenset(("A",))
        return inspect(
            root, tokens,
            [Writer("source_file", source, marker, allowed=allowed), Writer("screened_save", saved, marker, allowed=allowed)],
            [Receiver("reviewed_receiver", value, marker, allowed)],
        )
    raise ValueError("unknown writer control")
