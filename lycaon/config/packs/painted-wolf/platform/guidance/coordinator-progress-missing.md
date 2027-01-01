[host:coordinator-progress-missing]

`{{ tool }}` did not run: the plan has no rows. {% if can_write.plan_insert %}Add one for each deliverable with `sqlite3 {{ coordination_records }} "INSERT INTO plan(label) VALUES ('<deliverable>'), ('<deliverable>')"`{% else %}Record one open row for each deliverable{% endif %}, then retry the authorized action. For a user-visible page or terminal change, include a separate snapshot row and capture the running result before marking it done.
