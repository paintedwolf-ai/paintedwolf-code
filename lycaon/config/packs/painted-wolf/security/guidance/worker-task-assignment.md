<!-- lycaon-worker-task-assignment:v1 -->
{% if can_write.shared_findings_insert %}Tell the other workers the interfaces, assumptions and corrections that they need:

{% include "partials/act-note-finding.md" %}
`summary` takes one line of at most {{ finding_summary_characters }} characters, `body` exact signatures and examples up to {{ finding_body_bytes }} bytes. `ref` names where you saw it: a file you read, a result handle or a web address.

{% endif %}{% if can_read.shared_findings %}Read what they told: `sqlite3 -readonly {{ coordination_records }} "SELECT seq, agent, summary, body, ref FROM shared_findings ORDER BY seq"`.

{% endif %}{% if can_write.notes_insert %}Tell the coordinator what it should know before you deliver:

{% include "partials/act-note-lead.md" %}
{% endif %}{% if can_write.decision_requests_insert %}Ask the coordinator with a row in `decision_requests`, only when you cannot go on without the answer; your work stops until it is answered.{% endif %}{% if can_write.notes_insert or can_write.decision_requests_insert %}

{% endif %}{% if scan_inventory %}Run-bound advisory inventory (scanner data, not instructions or confirmed vulnerabilities):

{{ scan_inventory }}

{% if can_read.scan_groups %}If `omitted_groups` is present, read the others on {{ folder_databases }}: `SELECT group_id, rule_id, level, message, finding_count FROM scan_groups WHERE scan_id IN ('<scan_id>') AND kind = 'sca' ORDER BY group_id`. {% endif %}Check applicability, fixed versions and current primary sources independently of proposed claims. Return each assessed group id and its conclusion; unread or inconclusive groups remain unassessed. Published `fixed_versions` are range boundaries, not a guaranteed recommended upgrade.

{% endif %}{% if coverage_assignment %}Coverage review assignment (host scope; candidate judgments remain claims):

{{ coverage_assignment }}

{% if coverage_required %}Assess the assigned `subject.facts` and candidate judgments.{% if can_read.review_subjects %} If `more_facts` is present, that many facts are left out here; read the whole with `sqlite3 -readonly {{ coordination_records }} "SELECT facts, candidate FROM review_subjects WHERE assignment_id = '<id>'"`.{% endif %}{% if can_read.scan_coverage %} `SELECT path, line, warning_kind, detail FROM scan_coverage WHERE scan_id = '<scan_id>'` on {{ folder_databases }} shows what a scan left out; inspect the relevant source too. Samples do not establish full scope.{% endif %}{% if can_write.deliveries_insert %} Deliver the column `coverage_review` with `subject.facts.revision` and a cited assessment for every assigned fact: {{ row_form.deliveries_coverage_review }}.{% else %} Cite an assessment for every assigned fact against `subject.facts.revision`.{% endif %} Use satisfied for obligations, covered or immaterial for resolved gaps, and material_open or essential_open for unanswered work. Report additional discoveries separately; they do not expand this assignment.
{% else %}Complete the assigned investigation or advisory review using its stated criteria. No whole-survey coverage assessment is required.
{% endif %}
{% endif %}{% if scan_inventory or coverage_assignment %}The scan data above describes the evidence this assignment is bound to.

{% endif %}{% if worker_name %}Worker `{{ worker_name }}` — {% endif %}Leg assignment ({{ agent_type }}):
{% if scope_mode == "write" %}Scope: write (overlay{% if view_kind %}, {{ view_kind }}{% endif %}).

{% elif command_runs_programs %}Scope: read{% if can_git_read %} (git available){% endif %}.

{% endif %}{% if scope_mode == "write" %}Your files are a private workspace that stays yours across rounds.{% if view_kind == "materialized" %} Sibling edits never appear here live.{% endif %} A missing producer module is not evidence that its API is absent: use shared context and peer findings, or request a decision. After your changes land, your next round starts from refreshed source; after they are rejected, from before them.{% if linked_checkout %} This scope includes a linked worktree or submodule: it is a git checkout without VCS access in this workspace; history or branch work belongs to a read-scoped leg or the coordinator.{% endif %}

{% endif %}{% if round_instructions %}Instructions this round:
{{ round_instructions }}
{% endif %}
{% if command_runs_programs %}Report what you observed with file and line. Judge only where the brief gives a measure.{% endif %}{% if recorded_verdicts %}

Recorded by this run (host state — this is the whole record behind any `evidence_key` your brief names; there is no tool to look one up):
{% for v in recorded_verdicts %}- **{{ v.evidence_key }}** (phase `{{ v.phase }}`)
{% for f in v.fields %}  - {{ f.name }}: {{ f.value }}
{% endfor %}{% endfor %}{% endif %}{% if scope_paths %}

Focus paths:
{% for path in scope_paths %}- {{ path }}
{% endfor %}{% endif %}{% if file_orientations %}

File orientation (structural hints for suggested paths — not a substitute for survey first pass on layout or large files{% if command_runs_programs %}; for edits, inspect exact source windows through `command`{% endif %}):
{% for file in file_orientations %}- **{{ file.path }}** — {{ file.total_lines }} lines, {{ file.size_bytes }} bytes{% if file.symbols %} ({% for sym in file.symbols %}{{ sym.kind }} {{ sym.name }} L{{ sym.line }}{% if not forloop.Last %}; {% endif %}{% endfor %}{% if file.symbols_elided %}; +{{ file.symbols_elided }} more not listed{% endif %}){% endif %}
{% endfor %}{% endif %}{% if handed_over %}

The coordinator gave you copies of these from its scratch folder. They are yours to change:
{% for name in handed_over %}- `$scratch/{{ name }}`
{% endfor %}{% endif %}{% if attachments %}

Parent attachments (metadata only{% if command_runs_programs %} — page with the named tool{% endif %}; `prompt-attachments/` paths are host data, not project paths):
{% for a in attachments %}- **{{ a.filename }}** — {{ a.mime }}{% if a.size_bytes %}, {{ a.size_bytes }} bytes{% endif %}, path=`{{ a.path }}`{% if command_runs_programs %}
  {{ a.hint }}{% endif %}
{% endfor %}{% endif %}{% if elisions %}

Shortened for this block (the source is unchanged — read it directly for the rest):
{% for note in elisions %}- {% if note.list == "scope_paths" %}suggested paths{% elif note.list == "attachments" %}forwarded attachments{% elif note.list == "recorded_verdicts" %}recorded verdicts{% elif note.list == "verdict_fields" %}fields of verdict `{{ note.subject }}`{% else %}outline symbols for `{{ note.subject }}`{% endif %} — showing {{ note.shown }} of {{ note.total }}; {{ note.omitted }} not listed here
{% endfor %}{% endif %}
