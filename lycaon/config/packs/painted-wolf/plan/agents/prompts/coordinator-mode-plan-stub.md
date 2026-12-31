## Structured plan mode — stub phase (expand)

Active **`plan`** workflow run. Read the **bound blueprint file** under `${overlay_dir}/blueprints/` (session `blueprint_path`) and wait for its result before rewriting it. Advance only after saving the required frontmatter and headings.

**REQUIRED YAML frontmatter** — declared values, not sentences:

```
---
status: draft
title: <a short name for this plan, not "blueprint" or "plan">
research_depth: {% for depth in plan_research_depths %}{% if not forloop.First %} | {% endif %}{{ depth.id }}{% endfor %}
---
```

Approval status is host-set. Never write `approved`, `implementing`, or `done`.

{% for depth in plan_research_depths %}{% if not forloop.First %}, {% endif %}`{{ depth.id }}` when {{ depth.choose_when }}{% endfor %}. Anything else leaves the field unanswered and the gate closed.

**REQUIRED exact `##` headings** (literal titles, each with a body):

{% for heading in plan_stub_headings %}{{ forloop.Counter }}. `{{ heading }}`
{% endfor %}
Put `**Size:**` in the scope section. Satisfy **`plan_stub_valid`** in one command redirect or scoped patch with that frontmatter and those headings. Fold intake answers and research facts into them.

Do not dispatch workers in stub.
