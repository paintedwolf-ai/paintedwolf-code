"""Durable D11 admission and Fireworks Standard usage accounting.

Amounts are integer nano-US dollars. An uncertain call remains reserved at
its upper bound until its provider usage can be established.
"""
from __future__ import annotations

from contextlib import contextmanager
from dataclasses import dataclass
from pathlib import Path
import sqlite3

from .fixtures import SCENARIOS


MODEL = "accounts/fireworks/models/glm-5p3-flash"
PROVIDER_ID = "fireworks-1"
PRICING_URL = "https://fireworks.ai/pricing"
CAP_NANODOLLARS = 10_000_000_000
UNCACHED_INPUT_RATE = 150
CACHED_INPUT_RATE = 30
OUTPUT_RATE = 500
PLATFORMS = ("darwin", "linux")


class SpendRefused(RuntimeError):
    """The authorized case or remaining budget does not permit another call."""


def _token_counts(*counts: int) -> None:
    if any(type(count) is not int or count < 0 for count in counts):
        raise ValueError("Token counts must be nonnegative integers.")


@dataclass(frozen=True)
class Usage:
    input_tokens: int
    cached_input_tokens: int
    output_tokens: int

    def cost_nano_usd(self) -> int:
        _token_counts(self.input_tokens, self.cached_input_tokens, self.output_tokens)
        if self.cached_input_tokens > self.input_tokens:
            raise ValueError("Cached input exceeds total input.")
        return (
            (self.input_tokens - self.cached_input_tokens) * UNCACHED_INPUT_RATE
            + self.cached_input_tokens * CACHED_INPUT_RATE
            + self.output_tokens * OUTPUT_RATE
        )


class SpendLedger:
    def __init__(self, path: Path) -> None:
        self.path = path
        with self._db() as db:
            db.executescript("""
                CREATE TABLE IF NOT EXISTS chats (
                    session TEXT PRIMARY KEY,
                    platform TEXT NOT NULL,
                    selector TEXT NOT NULL,
                    UNIQUE (platform, selector)
                );
                CREATE TABLE IF NOT EXISTS chat_admission_details (
                    session TEXT PRIMARY KEY REFERENCES chats(session),
                    selector TEXT NOT NULL,
                    phase TEXT NOT NULL,
                    repetition INTEGER NOT NULL,
                    finding_class TEXT NOT NULL,
                    purpose TEXT NOT NULL
                );
                CREATE UNIQUE INDEX IF NOT EXISTS unique_followup_per_finding
                    ON chat_admission_details(finding_class, repetition) WHERE phase = 'followup';
                CREATE TABLE IF NOT EXISTS calls (
                    request TEXT PRIMARY KEY,
                    session TEXT NOT NULL REFERENCES chats(session),
                    input_limit INTEGER NOT NULL,
                    output_limit INTEGER NOT NULL,
                    reserved INTEGER NOT NULL,
                    input_tokens INTEGER,
                    cached_input_tokens INTEGER,
                    output_tokens INTEGER,
                    charged INTEGER,
                    bound_breached INTEGER NOT NULL DEFAULT 0
                );
                CREATE TABLE IF NOT EXISTS transport_faults (
                    request TEXT PRIMARY KEY REFERENCES calls(request),
                    code TEXT NOT NULL
                );
            """)

    @contextmanager
    def _db(self):
        db = sqlite3.connect(self.path, timeout=15)
        try:
            db.execute("PRAGMA foreign_keys = ON")
            with db:
                yield db
        finally:
            db.close()

    def admit_chat(
        self, platform: str, selector: str, session: str, *, phase: str = "offline",
        repetition: int = 1, finding_class: str = "", purpose: str = "",
    ) -> None:
        """Reserve an identified scenario, repetition or bounded follow-up slot."""
        if platform not in PLATFORMS or selector not in {case.selector for case in SCENARIOS} or not session:
            raise SpendRefused("Chat is outside the GB09 scenario and platform matrix.")
        if type(repetition) is not int:
            raise SpendRefused("A chat repetition must be an integer.")
        if phase == "offline":
            admitted = repetition == 1 and not (finding_class or purpose)
            slot = selector
        elif phase == "smoke":
            admitted = selector == "explain-four-files" and repetition == 1 and not (finding_class or purpose)
            slot = f"smoke:{selector}"
        elif phase == "qualification":
            admitted = 1 <= repetition <= 3 and not (finding_class or purpose)
            slot = f"qualification:{repetition}:{selector}"
        elif phase == "followup":
            finding_class, purpose = finding_class.strip(), purpose.strip()
            admitted = 1 <= repetition <= 2 and bool(finding_class and purpose)
            # The separate unique index imposes the cross-platform per-finding limit.
            slot = f"followup:{repetition}:{finding_class}"
        else:
            raise SpendRefused("Invalid GB09 admission phase.")
        if not admitted:
            raise SpendRefused("Chat exceeds its GB09 phase or repetition scope.")
        with self._db() as db:
            db.execute("BEGIN IMMEDIATE")
            try:
                db.execute("INSERT INTO chats VALUES (?, ?, ?)", (session, platform, slot))
                db.execute(
                    "INSERT INTO chat_admission_details VALUES (?, ?, ?, ?, ?, ?)",
                    (session, selector, phase, repetition, finding_class, purpose),
                )
            except sqlite3.IntegrityError as error:
                raise SpendRefused("The chat or its GB09 slot has already been admitted.") from error

    def admission_receipt(self, session: str) -> dict:
        with self._db() as db:
            db.row_factory = sqlite3.Row
            row = db.execute(
                """SELECT chats.platform, details.* FROM chat_admission_details details
                   JOIN chats USING (session) WHERE details.session = ?""", (session,),
            ).fetchone()
        if row is None:
            raise SpendRefused("The requested GB09 admission has no phase receipt.")
        return dict(row)

    def reserve(self, session: str, request: str, *, max_input: int, max_output: int) -> int:
        """Set aside a call's no-cache upper bound before it reaches Fireworks."""
        _token_counts(max_input, max_output)
        if not request or max_input == 0 or max_output == 0:
            raise ValueError("An identified request requires positive input and output bounds.")
        reserved = Usage(max_input, 0, max_output).cost_nano_usd()
        with self._db() as db:
            db.execute("BEGIN IMMEDIATE")
            if not db.execute("SELECT 1 FROM chats WHERE session = ?", (session,)).fetchone():
                raise SpendRefused("The request has no admitted D11 chat.")
            if db.execute("SELECT 1 FROM calls WHERE bound_breached = 1 LIMIT 1").fetchone():
                raise SpendRefused("A prior provider usage receipt exceeded its reserved bound.")
            if db.execute("SELECT 1 FROM transport_faults LIMIT 1").fetchone():
                raise SpendRefused("A prior provider receipt requires transport review.")
            current = db.execute("SELECT coalesce(sum(coalesce(charged, reserved)), 0) FROM calls").fetchone()[0]
            if current + reserved > CAP_NANODOLLARS:
                raise SpendRefused("The request would exceed the GB09 US$10.00 cap.")
            try:
                db.execute(
                    "INSERT INTO calls (request, session, input_limit, output_limit, reserved) VALUES (?, ?, ?, ?, ?)",
                    (request, session, max_input, max_output, reserved),
                )
            except sqlite3.IntegrityError as error:
                raise SpendRefused("This request already has a reservation.") from error
        return reserved

    def settle(self, request: str, usage: Usage) -> int:
        """Record exactly one provider receipt and release unused reservation."""
        charged = usage.cost_nano_usd()
        with self._db() as db:
            db.execute("BEGIN IMMEDIATE")
            prior = db.execute(
                "SELECT input_limit, output_limit, reserved, charged FROM calls WHERE request = ?",
                (request,),
            ).fetchone()
            if prior is None or prior[3] is not None:
                raise SpendRefused("Provider usage has no unsettled reservation.")
            max_input, max_output, reserved, _ = prior
            crossed = (
                usage.input_tokens > max_input or usage.output_tokens > max_output or charged > reserved
            )
            db.execute(
                """UPDATE calls SET input_tokens = ?, cached_input_tokens = ?, output_tokens = ?,
                   charged = ?, bound_breached = ? WHERE request = ?""",
                (usage.input_tokens, usage.cached_input_tokens, usage.output_tokens, charged, crossed, request),
            )
        if crossed:
            raise SpendRefused("Provider usage exceeded the admitted token bound.")
        return charged

    def record_transport_fault(self, request: str, code: str) -> None:
        with self._db() as db:
            db.execute(
                "INSERT INTO transport_faults VALUES (?, ?) ON CONFLICT(request) DO NOTHING",
                (request, code),
            )

    def call_receipts(self, session: str) -> list[dict]:
        with self._db() as db:
            db.row_factory = sqlite3.Row
            return [dict(row) for row in db.execute(
                "SELECT * FROM calls WHERE session = ? ORDER BY rowid", (session,),
            )]

    def summary(self) -> dict:
        with self._db() as db:
            count = db.execute("SELECT count(*) FROM chats").fetchone()[0]
            phases = dict(db.execute("""
                SELECT coalesce(details.phase, 'offline'), count(*)
                FROM chats LEFT JOIN chat_admission_details details USING (session)
                GROUP BY coalesce(details.phase, 'offline')
            """))
            charged, held, calls_unknown, breached = db.execute("""
                SELECT coalesce(sum(charged), 0),
                       coalesce(sum(CASE WHEN charged IS NULL THEN reserved END), 0),
                       count(*) FILTER (WHERE charged IS NULL), coalesce(sum(bound_breached), 0) FROM calls
            """).fetchone()
            faults = dict(db.execute("SELECT request, code FROM transport_faults ORDER BY request"))
        return {
            "provider": PROVIDER_ID,
            "model": MODEL,
            "price_schedule": "standard",
            "price_source": PRICING_URL,
            "chat_count": count,
            "chats_by_phase": phases,
            "charged_nano_usd": charged,
            "reserved_nano_usd": held,
            "unknown_calls": calls_unknown,
            "calls_outside_bound": breached,
            "transport_faults": faults,
            "cap_nano_usd": CAP_NANODOLLARS,
        }
