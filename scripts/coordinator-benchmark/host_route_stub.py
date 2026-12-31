"""Match requests to stand-in hosts by the route and the checkout rule of the real host."""
import re
from urllib.parse import parse_qs, urlencode, urlsplit

# The host refuses these unless the request names the checkout it means.
_CHECKOUT_ROUTES = re.compile(
    r"POST /v1/projects/[^/]+/(?:editor-documents|source(?:/rename|/copy|/versions/[^/]+/restore)?)"
    r"|(?:PUT|DELETE) /v1/projects/[^/]+/source"
)


def host_route(method: str, path: str) -> str:
    """Return path without its checkout target; fail where the host would refuse the request."""
    parsed = urlsplit(path)
    if not _CHECKOUT_ROUTES.fullmatch(f"{method} {parsed.path}"):
        return path
    query = parse_qs(parsed.query, keep_blank_values=True)
    target = query.pop("checkout_target", None)
    if target != ["project"] or "worktree_id" in query:
        raise AssertionError(f"{method} {path} must name the project checkout, and only that")
    return parsed._replace(query=urlencode(query, doseq=True)).geturl()
