`sqlite3 -readonly {{ coordination_records }} "SELECT name, state, reason, about, round FROM workers ORDER BY attention_rank"`
