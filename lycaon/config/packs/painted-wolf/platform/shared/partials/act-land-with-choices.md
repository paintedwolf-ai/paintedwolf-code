```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO landings(overlay_id, resolutions, dropped_paths) VALUES ('{% if result %}{{ result }}{% else %}<result handle>{% endif %}',
  json_array(json_object('path', 'PATH', 'action', 'keep_theirs'), json_object('path', 'PATH', 'content', 'THE WHOLE MERGED FILE')),
  json_array('PATH OR FOLDER TO LEAVE AS IT IS'));
SQL
```

Name every conflicting path once. `resolutions` takes {{ row_form.landings_resolutions }} (`keep_theirs` takes the worker's version, `keep_ours` leaves the project's, and `content` is your own merged file, for when both sides should stay). `dropped_paths` takes {{ row_form.landings_dropped_paths }}. Edits that do not overlap are joined without a choice. Write `json_array()` for a list that has nothing in it. {% include "partials/act-after-command.md" with after_command_files=true %}