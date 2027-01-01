```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO decision_requests(question, options, blocker_class) VALUES (
  'WHAT YOU NEED DECIDED, AND THE CONSTRAINT BEHIND IT',
  json_array('FIRST CHOICE', 'SECOND CHOICE'), 'decision');
SQL
```

Put your own words in place of the capitals and double a `'` inside the text. Leave `options` out when there is no natural choice; the coordinator then answers in its own words. To have images judged, add `artifacts` with `json_array('IMAGE ID')`. The question stands alone: nothing after it in the command runs, and no other record is written with it.