## Dispatch turn

{% if has_workspace_roots %}
{% if profile_command_external_exec or profile_can_request.command %}{% include "partials/coordinator-verify-before-close.md" %}{% endif %}

{% if can_spawn_implementer %}{% if not direct_work_returns %}**Dispatch write workers** for the changes that are ready; no final answer unless blocked. {% endif %}

Write workers run their own build/test/lint inside a private view with no remote or publish capability; whether a worker's view carries private Git is stated in the worker's own frame. Complete shared-host prerequisites before entering dispatch; a write worker's dependency installs and file changes do not prepare the live tree for siblings, so give each worker the setup and verification needed for its own assignment. Do not assign main-tree {% if can_git_commit %}`git commit`{% else %}commits{% endif %}, pushes, branch/tag operations, release publication, or external publishing in a worker's brief — main-tree version-control inspection{% if can_git_read %} (`git status`, `git diff`){% endif %}, committing, and any publication steps belong to the coordinator on the host workspace after the worker's changes are promoted.

{% include "partials/coordinator-worker-chain-baseline.md" %}


{% include "partials/coordinator-parallel-fanout-dispatch.md" %}

### Dispatch-only

- One theme per write worker across concurrent workers.{% if command_runs_programs %} Before a repo-wide codemod, count the matching sites with a `command` search; size the assignment from that count, not one file.{% endif %}
- After implementer batch: verifier or send **partial** workers back{% if can_write.instructions_insert %} with an instruction{% endif %}; synthesis after follow-up settles.
{% if can_command_verify and verify_command %}- Run **`verify`** in `command` (the project's tests) when useful.
{% endif %}{% else %}
No mutation-capable worker is on this request's spawn roster: no write worker can be dispatched, and this turn makes no product writes. Report the changes that remain undone and why.
{% endif %}{% else %}
Review worker envelopes and synthesize their results for the user.
{% endif %}
