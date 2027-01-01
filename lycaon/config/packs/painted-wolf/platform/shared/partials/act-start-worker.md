Start workers together in one statement, a row for each:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO workers(name, agent_type, brief, scope) VALUES
  ('NAME', 'AGENT', '{"goal":"GOAL","done_when":["WHEN IT IS DONE"]}', '{"mode":"read"}'),
  ('NAME', 'AGENT', '{"goal":"GOAL","done_when":["WHEN IT IS DONE"]}', '{"mode":"read"}');
SQL
```

Put your own words in place of the capitals, an agent of the roster for `AGENT`, and double a `'` inside the text. `brief` also takes the lists `known_facts`, `constraints` and `context_refs`. A worker that changes files needs the scope `{"mode":"write","paths":["PATH"]}`. Name further columns when they are needed: `files` (JSON list of files to begin with), `after_workers` (JSON list of names whose changes must land first), `shared_context`, and `review_of` with the handle of a result to review.