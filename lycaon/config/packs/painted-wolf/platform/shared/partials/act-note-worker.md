```sh
sqlite3 {{ coordination_records }} <<'SQL'
{% if worker_leg %}INSERT INTO notes(text, reply_to) VALUES ('WHAT IT SHOULD KNOW', json_array(<number>));{% else %}INSERT INTO notes(worker_id, text, reply_to) VALUES ('NAME', 'WHAT IT SHOULD KNOW', json_array(<number>));{% endif %}
SQL
```

`reply_to` holds the numbers of the messages that it answers; leave the column out when it answers none. A note informs the worker and starts no round.
