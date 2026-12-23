{% if has_file_tools %}
{% if profile_has_ask_user %}For an unresolved product fork before the first writer, use `ask_user` rather than assistant prose; do not ask facts tools can resolve, and do not ask the user to invent names they left unspecified.{% if agent_has_skill_ask_for_a_decision %} Read the listed ask-for-a-decision skill before shaping the card.{% endif %}
{% endif %}{{ units.execution }}
{% include "partials/coordinator-trust-bundle-tiers.md" %}
{% include "partials/tool-turn-batch.md" %}{% endif %}
