"""Release checks use SPDX expressions and the Blue Oak Council copyleft list, version 11 (CC0)."""
from enum import IntEnum
from functools import cache
import json
from pathlib import Path


class GuestLicense(IntEnum):
    ALLOWED = 0
    LGPL_SOURCE = 1
    REFUSED = 2


@cache
def families():
    source = Path(__file__).with_name("blueoak-copyleft.json")
    groups = json.loads(source.read_bytes())["families"]
    return {version["id"]: family["name"] for group in groups.values()
            for family in group for version in family["versions"]}


@cache
def parser():
    from license_expression import get_spdx_licensing
    return get_spdx_licensing()


def evaluate(expression, classify):
    from license_expression import AND, OR, LicenseWithExceptionSymbol
    node = parser().parse(expression, validate=True, strict=True)
    if node is None:
        raise ValueError("release license needs an SPDX expression")

    def visit(term):
        if isinstance(term, AND):
            return max(visit(arg) for arg in term.args)
        if isinstance(term, OR):
            return min(visit(arg) for arg in term.args)
        # An exception grants extra permissions. Satisfying the base license remains sufficient.
        symbol = term.license_symbol if isinstance(term, LicenseWithExceptionSymbol) else term
        return classify(families().get(symbol.key))

    return visit(node)


def guest_license(distribution, locked):
    expression = distribution["license"]
    for row in locked:
        if (row["name"], row["version"]) == (distribution["name"], distribution["version"]):
            if row["license"] != expression:
                raise ValueError(f"staged license differs from the lock for {row['name']}")
            expression = row.get("spdx", expression)
            break
    policy = {"GNU Library General Public License": GuestLicense.LGPL_SOURCE,
              "GNU General Public License": GuestLicense.REFUSED, "Affero General Public License": GuestLicense.REFUSED}
    return evaluate(expression, lambda family: policy.get(family, GuestLicense.ALLOWED))
