Record the verdict as a row:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO verdicts(verdict, cited_evidence) VALUES (
  json_object('verdict', 'VALUE'),
  json_array(json_object('path', 'PATH', 'line', <line>)));
SQL
```

Put your own values in place of the capitals, add the further members that this phase asks for, and write a `'` inside the text twice. An entry of `cited_evidence` names a `path` you read, with its `line`, or the `handle` of an observation. Web pages go into `cited_urls`, a `json_array` of their addresses.