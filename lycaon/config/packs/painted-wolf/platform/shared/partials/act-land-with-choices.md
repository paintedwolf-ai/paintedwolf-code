```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO landings(overlay_id, resolutions, dropped_paths) VALUES ('{% if result %}{{ result }}{% else %}<result handle>{% endif %}',
  json_array(json_object('path', 'PATH', 'action', 'keep_both'), json_object('path', 'PATH', 'content', 'THE WHOLE MERGED FILE')),
  json_array('PATH OR FOLDER TO LEAVE AS IT IS'));
SQL
```

Name every conflicting path once. `keep_both` joins the two sides, `keep_theirs` takes the worker's, `keep_ours` leaves the project's, and `content` is your own merged file. Write `json_array()` for a list that has nothing in it.