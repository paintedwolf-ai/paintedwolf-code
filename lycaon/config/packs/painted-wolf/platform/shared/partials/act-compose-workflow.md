From a template:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO workflow_compositions(template_id, params) VALUES
  ('TEMPLATE', json_object('NAME', 'VALUE'));
SQL
```

`SELECT id, summary, parameters FROM workflows WHERE source = 'template'` lists the templates; `params` takes {{ row_form.workflow_compositions_params }}. For a workflow of your own, give its YAML as text in `manifest` instead of the two columns. With `check_only` set to 1 the host checks it and keeps nothing.