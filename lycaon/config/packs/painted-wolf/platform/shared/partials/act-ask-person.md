```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO user_questions(question, response_type, options) VALUES (
  'YOUR QUESTION', 'single_choice', json_array('FIRST CHOICE', 'SECOND CHOICE'));
SQL
```

Put your own words in place of the capitals and double a `'` inside the text. The question takes 800 characters and two to six `options` ({{ row_form.user_questions_options }}), without an "other": the user can always answer in other words. `multi_choice` allows several options; for a free answer leave out `response_type` and `options`. To have images reviewed, give `artifacts` ({{ row_form.user_questions_artifacts }}) and no options; with `purpose` `'compare'` the user picks one of two to four images.{% if can_write.user_questions_insert_secret %} For a password or key, `response_type` is `'secret'` and `secret` takes only these keys: {{ row_form.user_questions_secret }}; you get the variable and a reference, never the value.{% endif %} The question stands alone: nothing after it in the command runs, and no other record is written with it.