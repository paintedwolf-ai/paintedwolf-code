- If you have only an outline and most of the file changes, {% if profile_has_command %}use targeted patches through `command` or split modules with staged redirects; {% endif %}never regenerate a large file in one turn.
{% if profile_command_mutation %}- Whole-document replacement edits (`replace-lines`) reject files over {{ native_edit_limit_mib }} MiB{% if profile_has_command %}; stream larger files through `command` (`sed`, `awk`, `jq`){% endif %}.{% endif %}
- Rewrite through tool calls across turns so each change lands and can be verified. Keep file contents out of message prose.
