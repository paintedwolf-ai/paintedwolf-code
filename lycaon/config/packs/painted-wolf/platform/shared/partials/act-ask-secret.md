```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO user_questions(question, response_type, secret) VALUES (
  'WHAT YOU NEED', 'secret', json_object('name', 'NAME', 'variable', 'VARIABLE', 'purpose', 'WHAT IT IS FOR'));
SQL
```
