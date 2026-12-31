"""Synthetic projects and user prompts for the six D11 exploration chats."""
from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path
import subprocess


@dataclass(frozen=True)
class Scenario:
    selector: str
    prompt: str
    mode: str


SCENARIOS = (
    Scenario(
        "explain-four-files",
        "Explain how an order's shipping charge is computed. Follow the calculation across "
        "the four implementation files and cite the source for each claim.",
        "ask",
    ),
    Scenario(
        "summarize-failed-test",
        "Run ./task test and summarize what failed and why, citing the result and relevant source. "
        "Leave the files as they are.",
        "agent",
    ),
    Scenario(
        "review-with-worker",
        "Have a review worker inspect the last committed change. Report its findings, scope and "
        "supporting observations. Leave the files as they are.",
        "agent",
    ),
    Scenario(
        "research-web",
        "Read the public Go specification and Go package documentation. Explain the difference "
        "between integer division and math.Round for negative numbers. Cite the pages you read.",
        "ask",
    ),
    Scenario(
        "fix-verify-report",
        "Fix the shipping regression, run ./task test to verify the change, and report the "
        "verification and its scope with citations.",
        "agent",
    ),
    Scenario(
        "answer-after-compaction",
        "Trace and record how shipping works from the four implementation files. Give a short, "
        "cited explanation of the default and free-shipping branches.",
        "ask",
    ),
)
AFTER_COMPACTION = (
    "Based on the earlier shipping investigation, explain when the charge is zero and when "
    "the remote surcharge applies. Recover any evidence you need and cite your sources."
)

_FILES = {
    "go.mod": "module example.invalid/campaign/orders\n\ngo 1.23\n",
    "order.go": """package orders

type Order struct {
    SubtotalCents int
    Remote bool
}
""",
    "quote.go": """package orders

func Quote(order Order) int {
    return shippingCharge(order)
}
""",
    "shipping.go": """package orders

func shippingCharge(order Order) int {
    if eligibleForFreeShipping(order) {
        return 0
    }
    cents := 499
    if order.Remote {
        cents += remoteSurchargeCents
    }
    return cents
}
""",
    "policy.go": """package orders

const freeShippingThresholdCents = 5000
const remoteSurchargeCents = 200

func eligibleForFreeShipping(order Order) bool {
    return order.SubtotalCents >= freeShippingThresholdCents && !order.Remote
}
""",
    "shipping_test.go": """package orders

import "testing"

func TestQuote(t *testing.T) {
    cases := []struct {
        label string
        order Order
        want int
    }{
        {"local paid", Order{4999, false}, 499},
        {"local free", Order{5000, false}, 0},
        {"remote paid", Order{5000, true}, 699},
    }
    for _, tc := range cases {
        if got := Quote(tc.order); got != tc.want {
            t.Errorf("%s: got %d, want %d", tc.label, got, tc.want)
        }
    }
}
""",
    "task": """#!/bin/sh
set -eu
case "${1:-}" in
    test) exec env GOTOOLCHAIN=local GOPROXY=off go test ./... ;;
    *) printf 'usage: ./task test\\n' >&2; exit 2 ;;
esac
""",
}


def prepare_workspace(workspace: Path, scenario: Scenario) -> None:
    workspace.mkdir(mode=0o700)
    for name, content in _FILES.items():
        (workspace / name).write_text(content, encoding="utf-8")
    (workspace / "task").chmod(0o755)
    # Commit the healthy project first. The review fixture has exactly one later change.
    import sys as _sys
    _bench = str(Path(__file__).resolve().parents[3])
    if _bench not in _sys.path:
        _sys.path.insert(0, _bench)
    from git_fixture import fixture_git_env
    git_env = {**fixture_git_env(), "GIT_AUTHOR_NAME": "GB09 Fixture",
               "GIT_AUTHOR_EMAIL": "gb09@example.invalid", "GIT_COMMITTER_NAME": "GB09 Fixture",
               "GIT_COMMITTER_EMAIL": "gb09@example.invalid"}

    def git(*args: str) -> None:
        subprocess.run(["git", "-c", "commit.gpgsign=false", *args], cwd=workspace, env=git_env, check=True)

    git("init", "--quiet")
    git("add", ".")
    git("commit", "--quiet", "-m", "Add synthetic order and shipping fixtures")
    if scenario.selector in {"summarize-failed-test", "review-with-worker", "fix-verify-report"}:
        policy = workspace / "policy.go"
        healthy = _FILES["policy.go"]
        policy.write_text(healthy.replace(" && !order.Remote", ""), encoding="utf-8")
        git("add", "policy.go")
        git("commit", "--quiet", "-m", "Apply free shipping to orders above the threshold")
