## Covered source page
{% for msg in recent_messages %}- message_id={{ msg.message_id }} ordinal={{ msg.ordinal }} part={{ msg.part }}{% if msg.more %} more=true{% else %} more=false{% endif %} role={{ msg.role }} origin={{ msg.origin }} authority={{ msg.authority }} trust_tier={{ msg.trust_tier }}{% if msg.compaction_strategy %} compaction_strategy={{ msg.compaction_strategy }}{% endif %}{% if msg.host_secret_redaction %} host_secret_redaction=true [host redacted secret values; sources unchanged by redaction]{% endif %}{% if msg.host_secret_references %} host_secret_references=true [host wrote protected values as references; sources still hold the values; copy references exactly]{% endif %}{% if msg.result_tool %} result_tool={{ msg.result_tool }}{% endif %}{% if msg.result_call_id %} result_call_id={{ msg.result_call_id }}{% endif %}{% if msg.evidence_handles %} evidence_handles={{ msg.evidence_handles }}{% endif %}
{{ msg.payload }}
{% endfor %}

## Accepted clues (read-only context)
{{ prior_continuation }}
{% if current_request %}
## Current request (relevance only)
The host retains this request verbatim. Use it to select relevant observations; do not replace it with summary fields.
{{ current_request }}
{% endif %}
## Summary instructions
Add observations from the covered page.
- Use accepted clues as context. Return only supported additions from this page.
- Identify changes to earlier observations as new events. Distinguish completed effects from attempted actions; record a result awaiting verification as a fact stated as unverified.
- Keep paths and usable receipt, process, or message references needed to resume or inspect results.
- Write one observation per item. If no outcome is shown, report only what the page records.

## Output schema
Include all arrays in one JSON object. Use nonempty strings of at most {{ max_item_chars }} Unicode characters.
{% for field in summary_fields %}- "{{ field.name }}" {{ field.min }}–{{ field.max }} items.
{% endfor %}
