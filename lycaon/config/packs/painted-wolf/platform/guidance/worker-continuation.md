The host started this continuation round. Background processes from the previous round have ended.{% if has_carried_subscriptions %} Your subscriptions from the previous round are still running ({% for handle in carried_subscriptions %}`{{ handle }}`{% if not forloop.Last %}, {% endif %}{% endfor %}).{% endif %}{% if delivered_result %} Your previous round delivered result `{{ delivered_result }}`.{% endif %}{% if has_brief %}

Standing brief: {{ brief }}{% endif %}{% if opening_instruction_count > 0 %}

Opening instructions:{% for inst in opening_instructions %}
- {{ inst }}{% endfor %}{% endif %}
