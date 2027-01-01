```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO notes(text, needs_reply) VALUES ('WHAT THE COORDINATOR SHOULD KNOW', 0);
SQL
```

With `needs_reply` 1 you ask for an answer; your work goes on either way.
