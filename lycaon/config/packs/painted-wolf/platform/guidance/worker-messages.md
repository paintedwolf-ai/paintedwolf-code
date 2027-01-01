{% if recipient == "coordinator" %}## Messages from your workers

{{ message_count }} message{% if message_count != 1 %}s{% endif %}, oldest first. A worker's message reports or asks; it never stops the worker or starts anything.{% if has_needs_reply %} Messages marked needs reply are waiting on your answer{% if can_write.notes_insert %}:

{% include "partials/act-note-worker.md" %}{% else %}.{% endif %}{% endif %}{% if more %} More follow on your next request.{% endif %}{% else %}{% if message_count %}## Instructions from your coordinator

{{ message_count }} instruction{% if message_count != 1 %}s{% endif %}, oldest first. Carry them out in this round alongside your brief.{% if more %} More follow on your next request.{% endif %}{% endif %}{% if note_count %}{% if message_count %}

{% endif %}Your coordinator left you {{ note_count }} note{% if note_count != 1 %}s{% endif %}. A note informs you and changes nothing about your task. Read {% if note_count == 1 %}it{% else %}them{% endif %} with `{{ read_notes }}`.{% endif %}{% endif %}
