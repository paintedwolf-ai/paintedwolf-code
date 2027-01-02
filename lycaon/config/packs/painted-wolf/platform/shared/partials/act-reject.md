```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO rejections(overlay_id, reason) VALUES ('{% if result %}{{ result }}{% else %}RESULT HANDLE{% endif %}', 'WHY');
SQL
```

{% include "partials/act-after-command.md" %}
