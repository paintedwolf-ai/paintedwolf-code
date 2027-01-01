```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO shared_findings(summary, body, ref) VALUES ('ONE LINE', 'EXACT SIGNATURE OR EXAMPLE', 'PATH');
SQL
```
