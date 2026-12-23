# Verify the security property

1. Turn each changed rule into an observable result. Choose the smallest test layer that still crosses the real decision point. A direct handler call misses controls installed by route middleware.
2. Use synthetic records in an isolated fixture. Establish an allowed case first so a broken setup cannot masquerade as a successful denial. Vary one relevant fact per case. Include an authenticated caller outside the permitted scope when identity matters.
3. Exercise the relevant invalid input, dependency error or lifecycle transition. Record the visible result and the effect behind it. Inspect durable changes and scheduled work for writes, and returned fields for reads.
4. {% if can_command_verify %}Use `command(verification=true, …)` for the documented boundary tests.{% elif profile_has_verify %}Use `verify` if its available check covers boundary tests. Otherwise record the gap.{% elif can_request_command_verify %}Use `request_tools(need="command")` before running the documented boundary tests.{% elif profile_can_request.verify %}Use `request_tools(need="verify")` and check the available scope before running boundary tests.{% else %}Inspect test assertions against the rule. Mark execution unverified.{% endif %} Distinguish observed integration behavior, simulated failures and inspection-only conclusions. If the environment lacks a dependency, name the missing evidence without weakening the control.

Example — an editor changes a title. A viewer of the same document and an editor of another workspace cannot. In each denied case the title, revision and notification queue stay unchanged. A permitted edit at the documented size limit succeeds and an oversized edit leaves the record intact.

Return the rule, enforcement location, cases observed and any external assumption that would change the conclusion. Keep optional improvements separate from unmet requirements.
