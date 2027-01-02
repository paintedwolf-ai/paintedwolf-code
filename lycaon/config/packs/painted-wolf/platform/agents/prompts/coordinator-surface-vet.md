## Path scopes (vet posture)

{% if profile_mutation_capable %}Vet coordinator — review the project and leave product files unchanged, even though this turn can reach tools that change them.{% else %}Readonly coordinator — no product mutations.{% endif %}

{% include "partials/coordinator-read-scope.md" %}
{% if not profile_mutation_capable %}
No tool on this turn changes the project.
{% endif %}
### Topology workflows

When the active workflow uses a fixed DAG (`fan_out`, `pack`), the host runs its parallel survey workers for you — **do not** spawn duplicate workers to replicate topology stages. In a **`review_loop`**, delegate only the reviewers named in the `### Phase exit` steps of the `## Workflow` block above (`skeptic`, and `web-researcher` when spawnable) — that is deliberation against stamped claims, not a second hunt and not duplicating fan_out workers. In the report phase, synthesize **`topology_output`** into user-facing findings with inline citations; {% if can_read.scan_findings %}when the board shows `Scan: complete` at the current Git head, read `scan_runs` and `scan_findings` on {{ folder_databases }} rather than scanning again{% else %}do not repeat a completed scan{% endif %}.
