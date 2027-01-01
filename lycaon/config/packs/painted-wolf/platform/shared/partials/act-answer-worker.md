```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO decision_answers(request_id, answer) VALUES ('{{ answer_request_id|default:"REQUEST ID" }}', 'YOUR ANSWER');
SQL
```

The answer is the number or the text of an option, or your own words; double a `'` inside it. The worker goes on with it at once.{% if can_write.user_questions_insert %} When you pass on what the user answered to a question of yours, also set `relayed_question_id` to `(SELECT question_id FROM user_questions ORDER BY answered_at DESC LIMIT 1)`.{% endif %}