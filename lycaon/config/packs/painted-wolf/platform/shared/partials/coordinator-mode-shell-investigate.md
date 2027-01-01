{% if has_file_tools %}
{% if can_write.user_questions_insert %}For an unresolved product fork before the first writer, ask the user with a question row rather than assistant prose; do not ask facts tools can resolve, and do not ask the user to invent names they left unspecified.{% if agent_has_skill_ask_for_a_decision %} Read the listed ask-for-a-decision skill before shaping the card.{% endif %}
{% endif %}{{ units.execution }}{% endif %}
