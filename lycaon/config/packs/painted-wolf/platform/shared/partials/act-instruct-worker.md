```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO instructions(worker_id, text) VALUES ('{% if instruct_worker %}{{ instruct_worker }}{% else %}NAME{% endif %}', 'WHAT TO DO');
SQL
```

`worker_id` takes the worker's name; double a `'` inside the text. A working worker reads it before its next model call; one between rounds starts its next round. `goal` sets a new goal.
