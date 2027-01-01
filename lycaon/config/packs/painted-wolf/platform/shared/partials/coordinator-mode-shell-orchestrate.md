{% include "partials/coordinator-mode-orchestrate-invariants-edits.md" %}
{% if can_write.user_questions_insert %}Ask the user mid-batch only for a blocking preference fork or artifact judgment that changes the next action.{% if agent_has_skill_ask_for_a_decision %} Read the listed ask-for-a-decision skill before shaping the card.{% endif %}
{% endif %}{{ units.execution }}{% if has_workspace_roots %}
{% include "partials/coordinator-mode-orchestrate-pacing.md" %}{% endif %}{% include "partials/coordinator-mode-orchestrate-cycle.md" %}
