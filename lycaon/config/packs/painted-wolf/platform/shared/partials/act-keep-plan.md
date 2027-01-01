Add open rows with:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO plan(label) VALUES ('DELIVERABLE'), ('DELIVERABLE');
SQL
```

Double a `'` inside a label.{% if can_write.plan_update %} Change a row with `sqlite3 {{ coordination_records }} "UPDATE plan SET state = 'done' WHERE id = <number>"`.{% endif %} `sqlite3 -readonly {{ coordination_records }} "SELECT id, label, state FROM plan ORDER BY position"` shows them.
