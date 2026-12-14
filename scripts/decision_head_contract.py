"""Shared semantic contract for decision head roles and turn-kind veto identity.

Resolves decision head identities directly from ``lycaon/internal/decide/decide.go``
and turn-kind identities from ``lycaon/internal/coordinator/turnload/catalog.go``
(cross-checked against ``decisions.yaml``). Neither JSON key order nor the presence
of a ``corpus`` metadata field identifies the preload head or veto kind.
"""

from __future__ import annotations

from functools import lru_cache
from pathlib import Path
import re

_HEAD_CONST_RE = re.compile(r'^\s*(?:const\s+)?(Head[A-Za-z0-9]+)\s+Head\s*=\s*"([^"]+)"', re.M)
_KIND_CONST_RE = re.compile(r'^\s*(?:const\s+)?(Kind[A-Za-z0-9]+)\s*=\s*"([^"]+)"', re.M)

_PRELOAD_HEAD_SYMBOL = "HeadTurnLoad"
_REQUIRED_RELEASE_HEAD_SYMBOLS = ("HeadTurnLoad", "HeadUnitRank", "HeadCodeRank")
_OPTIONAL_RELEASE_HEAD_SYMBOLS = ("HeadWebRank",)
_VETO_KIND_SYMBOL = "KindAnswerOnly"


def repo_root() -> Path:
    return Path(__file__).resolve().parent.parent


def default_decide_go_path() -> Path:
    return repo_root() / "lycaon" / "internal" / "decide" / "decide.go"


def default_turnload_catalog_go_path() -> Path:
    return repo_root() / "lycaon" / "internal" / "coordinator" / "turnload" / "catalog.go"


def default_decisions_yaml_path() -> Path:
    return (
        repo_root()
        / "lycaon"
        / "config"
        / "packs"
        / "painted-wolf"
        / "platform"
        / "host"
        / "decisions.yaml"
    )


@lru_cache(maxsize=8)
def _load_head_constants_cached(path_str: str) -> dict[str, str]:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"decide head declaration file not found: {path}")
    text = path.read_text(encoding="utf-8")
    consts = {name: value for name, value in _HEAD_CONST_RE.findall(text)}
    if not consts:
        raise ValueError(f"no Head constants found in {path}")
    return consts


def declared_head_constants(*, decide_go_path: Path | None = None) -> dict[str, str]:
    """Return ``{GoSymbol: wire_name}`` for every ``Head`` constant in ``decide.go``."""
    path = decide_go_path if decide_go_path is not None else default_decide_go_path()
    return dict(_load_head_constants_cached(str(path.resolve())))


def _require_head_symbols(symbols: tuple[str, ...], *, decide_go_path: Path | None = None) -> tuple[str, ...]:
    consts = declared_head_constants(decide_go_path=decide_go_path)
    missing = [symbol for symbol in symbols if not consts.get(symbol)]
    if missing:
        raise ValueError(f"decide.go missing required Head constant(s): {', '.join(missing)}")
    return tuple(consts[symbol] for symbol in symbols)


def preload_head_name(*, decide_go_path: Path | None = None) -> str:
    """Return the semantic preload head name (``decide.HeadTurnLoad``)."""
    return _require_head_symbols((_PRELOAD_HEAD_SYMBOL,), decide_go_path=decide_go_path)[0]


def is_preload_head(name: str, *, decide_go_path: Path | None = None) -> bool:
    """Return True iff ``name`` is the semantic preload head role (``decide.HeadTurnLoad``)."""
    return name == preload_head_name(decide_go_path=decide_go_path)


def required_release_head_names(*, decide_go_path: Path | None = None) -> tuple[str, ...]:
    """Return the mandatory release head names independent of any manifest."""
    return _require_head_symbols(_REQUIRED_RELEASE_HEAD_SYMBOLS, decide_go_path=decide_go_path)


def required_release_heads(*, decide_go_path: Path | None = None) -> frozenset[str]:
    """Return the frozenset of mandatory release head names."""
    return frozenset(required_release_head_names(decide_go_path=decide_go_path))


def optional_release_head_names(*, decide_go_path: Path | None = None) -> tuple[str, ...]:
    """Return the optional release head names (``decide.HeadWebRank``)."""
    return _require_head_symbols(_OPTIONAL_RELEASE_HEAD_SYMBOLS, decide_go_path=decide_go_path)


def optional_release_heads(*, decide_go_path: Path | None = None) -> frozenset[str]:
    """Return the frozenset of optional release head names."""
    return frozenset(optional_release_head_names(decide_go_path=decide_go_path))


def allowed_release_heads(*, decide_go_path: Path | None = None) -> frozenset[str]:
    """Return all head names permitted in a decision release manifest."""
    return required_release_heads(decide_go_path=decide_go_path) | optional_release_heads(
        decide_go_path=decide_go_path
    )


@lru_cache(maxsize=8)
def _load_turn_kind_constants_cached(path_str: str) -> dict[str, str]:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"turnload catalog declaration file not found: {path}")
    text = path.read_text(encoding="utf-8")
    consts = {name: value for name, value in _KIND_CONST_RE.findall(text)}
    if not consts:
        raise ValueError(f"no Kind constants found in {path}")
    return consts


def declared_turn_kind_constants(*, catalog_go_path: Path | None = None) -> dict[str, str]:
    """Return ``{GoSymbol: wire_name}`` for ``Kind*`` constants in ``turnload/catalog.go``."""
    path = catalog_go_path if catalog_go_path is not None else default_turnload_catalog_go_path()
    return dict(_load_turn_kind_constants_cached(str(path.resolve())))


@lru_cache(maxsize=8)
def _load_decision_kind_names_cached(path_str: str) -> tuple[str, ...]:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"decisions catalog not found: {path}")
    kinds: list[str] = []
    in_turn = False
    in_kind = False
    in_options = False
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw_line) - len(raw_line.lstrip(" "))
        if indent == 0:
            in_turn = stripped == "turn:"
            in_kind = False
            in_options = False
            continue
        if not in_turn:
            continue
        if indent == 2:
            in_kind = stripped == "kind:"
            in_options = False
            continue
        if not in_kind:
            continue
        if indent == 4:
            in_options = stripped == "options:"
            continue
        if indent == 6 and in_options and ":" in stripped:
            key = stripped.split(":", 1)[0].strip()
            if key and key not in kinds:
                kinds.append(key)
    if not kinds:
        raise ValueError(f"no turn.kind.options declared in {path}")
    return tuple(kinds)


def decision_kind_names(*, decisions_path: Path | None = None) -> tuple[str, ...]:
    """Return declared turn decision kind options from ``decisions.yaml``."""
    path = decisions_path if decisions_path is not None else default_decisions_yaml_path()
    return _load_decision_kind_names_cached(str(path.resolve()))


def veto_kind_name(
    *,
    decisions_path: Path | None = None,
    catalog_go_path: Path | None = None,
) -> str:
    """Return the validated semantic veto turn-kind (``turnload.KindAnswerOnly``).

    Resolves ``KindAnswerOnly`` from ``turnload/catalog.go`` and verifies that it
    is declared in ``decisions.yaml`` ``turn.kind.options``, independent of option
    ordering.
    """
    consts = declared_turn_kind_constants(catalog_go_path=catalog_go_path)
    target = consts.get(_VETO_KIND_SYMBOL)
    if not target:
        raise ValueError(f"turnload/catalog.go missing {_VETO_KIND_SYMBOL} constant")
    declared = decision_kind_names(decisions_path=decisions_path)
    if target not in declared:
        raise ValueError(
            f"veto kind {target!r} ({_VETO_KIND_SYMBOL}) is not declared in decisions.yaml "
            f"turn.kind.options (declared: {', '.join(declared)})"
        )
    return target
