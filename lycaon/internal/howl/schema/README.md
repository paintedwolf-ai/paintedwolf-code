# Workspace SQLite schema v1

DDL SHA-256 69f14360622f2098f231269fd475394958182a0ef0f953b13de2aa4ab227a33b

Generated from [schema.sql](schema.sql). Run `./task codegen:workspace-schema` to regenerate this reference.

Graph relations are read-only virtual tables. Their logical indexes describe planner lookups. SQLite reports virtual declarations in sqlite_master and omits physical graph indexes. Use .schema for the logical declarations.

A graph read requires access to every referenced root. A statement ends with status 3 when something that was left out or could not be resolved may belong to its answer. An empty result without status 3 means that nothing matches. A statement narrows this when it reads one table and joins its conditions with AND: an equality on path, a path prefix, and in calls also an equality on caller_id, callee or callee_id. In every other statement, everything that was left out counts. Coverage describes each file and relation as a whole, so an incomplete row there does not by itself make an answer incomplete. Columns used only by filters or ordering count like projected ones. An unknown call result use affects calls.returned and calls.result_use.

Catalog rows describe authorized investigations and edit previews. Request tables accept reviewed intent inputs. Neither table family grants permission to change project files.

## snapshot

```sql
CREATE TABLE snapshot(schema_version INTEGER NOT NULL, snapshot_id TEXT NOT NULL PRIMARY KEY, root TEXT NOT NULL);
```

## capabilities

```sql
CREATE TABLE capabilities(lang TEXT NOT NULL, relation TEXT NOT NULL, construct TEXT NOT NULL, support TEXT NOT NULL CHECK(support IN ('supported', 'partial', 'inapplicable')), reason TEXT, PRIMARY KEY(lang,relation,construct));
```

## files

```sql
CREATE TABLE files(path TEXT NOT NULL PRIMARY KEY, lang TEXT NOT NULL, digest TEXT NOT NULL);
```

## nodes

```sql
CREATE TABLE nodes(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, parent_id TEXT, lang TEXT NOT NULL);
```

## definitions

```sql
CREATE TABLE definitions(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, lang TEXT NOT NULL);
```

## refs

```sql
CREATE TABLE refs(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, target_id TEXT, owner_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, resolution TEXT NOT NULL);
```

## imports

```sql
CREATE TABLE imports(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, module TEXT NOT NULL, name TEXT NOT NULL, local_name TEXT, target_path TEXT, package_id TEXT, resolution TEXT NOT NULL);
```

module is the imported module and name the imported member, empty when the module itself is imported. For Go, JavaScript and TypeScript, module is the text of the import. For other languages its parts are joined by dots, and in Rust and Cairo a path into another package begins with the name of that package. local_name is the name the import has in its file. It is NULL when the import binds none, and for a Go import without an alias whose package is not in this project. package_id is the requires row of packages that decides the import.

## packages

```sql
CREATE TABLE packages(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, role TEXT NOT NULL CHECK(role IN ('declares', 'requires')), ecosystem TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL, local_path TEXT);
```

One row for each package that a manifest declares or requires, with the version as the manifest writes it. local_path is set when the package is taken from a directory. capabilities says for which languages manifests are read.

## exports

```sql
CREATE TABLE exports(package_id TEXT NOT NULL, module TEXT NOT NULL, package_name TEXT, name TEXT NOT NULL, definition_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL);
```

One row for each name that other projects can import, under the module path they write. package_id is the declaring row of packages. definition_id is NULL when the name does not stand for one declaration of this project. path and line then give the statement that exports it. package_name is the name in the package clause of a Go package, which an import without an alias goes by. An npm package without an exports field has only its main module here.

## calls

```sql
CREATE TABLE calls(caller TEXT NOT NULL, callee TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, returned INTEGER CHECK(returned IN (0,1)), site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT NOT NULL, callee_id TEXT NOT NULL, col INTEGER NOT NULL, result_use TEXT NOT NULL, lang TEXT NOT NULL);
```

## unresolved_calls

```sql
CREATE TABLE unresolved_calls(site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT, spelling TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, reason TEXT NOT NULL, bounded INTEGER NOT NULL CHECK(bounded IN (0,1)), import_id TEXT, qualifier TEXT, member TEXT);
```

A call through an import has its import_id, and in member the name it reaches in the imported module. A Go import without an alias takes its name from the package it imports. When that package is not in this project, import_id is NULL and qualifier has the name written in the call. It belongs to the import with a NULL local_name, in the same file, whose exports have that package_name in the project that declares them.

Every call site without a unique proven callee is listed here instead of in calls, with exactly one reason. When an incomplete read of calls leaves sites out, its diagnostic ends with `unresolved_calls=N`, the number of such sites that may belong to the statement's answer.

- `dynamic_receiver` means a member call whose receiver is a run-time value: a variable, the current instance, an element, a call result or a name bound to a parameter or local value. It is never looked up by member name.
- `dynamic_dispatch` means the callee is a computed expression, not a name or member path.
- `shadowed_binding` means the callee name is rebound in its scope before the call.
- `unresolved_target` means no declaration or import binds the callee or receiver name in scope.
- `lexical_binding` means a local declaration binds the name, but no candidate accepts the call's arguments.
- `conflicting_binding` means the name is both imported and declared in the same scope.
- `wildcard_import` means a wildcard import in scope could supply the name.
- `import_binding` means the name is imported, but the indexed origin has no unique exported callable of that name.
- `ambiguous_import` means the imported module is missing, has several origins or belongs to an incomplete index.
- `ambiguous_module` means the import specifier resolves to no module or to several.
- `origin_left_out` means the module, package or directory set is uncertain because the inventory is partial or files were left out.
- `parse_recovery` means a syntax error in the caller's file may hide a declaration or import of the name.
- `outside_scope` means the module, package or directory set could include files outside the path prefix, and no whole-inventory export index was available.
- `conflicting_export` means a module on the reexport chain also declares the name directly.
- `reexport_limit` means the reexport chain is longer than the candidate limit.
- `unproven_submodule` means the member of an imported package names a submodule that is not proven imported, or that has no unique exported function of that name.
- `incomplete_package` means a package-level name was read while the package or module index was incomplete.
- `static_member` means a member of a declared class or module that is not exactly one function.
- `template_scope` means a template event handler, resolved against the component instance rather than the module.
- `constructor_call` means the call constructs an object of the named type. A function with the name of the type is not its constructor.
- `undeclared_macro` means a macro call whose macro is not proven to be in scope. call_candidates lists the project's macros of that name, never a function.
- `undeclared_event` means an emitted event whose declaration is not proven to be in scope. call_candidates lists the project's events of that name, never a function.
- `unknown_callable` means the only candidate is not a function.
- `ambiguous_target` means several candidates remain, all listed in call_candidates.
- `candidate_overflow` means more candidates exist than call_candidates retains.
- `candidate_budget` means the file's candidate budget was exhausted before every candidate was retained.

## call_candidates

```sql
CREATE TABLE call_candidates(site_id TEXT NOT NULL, candidate_id TEXT NOT NULL, basis TEXT NOT NULL, PRIMARY KEY(site_id,candidate_id));
```

## candidates_by_target

```sql
CREATE INDEX candidates_by_target ON call_candidates(candidate_id,site_id);
```

## parameters

```sql
CREATE TABLE parameters(id TEXT NOT NULL PRIMARY KEY, function_id TEXT NOT NULL, position INTEGER NOT NULL, name TEXT);
```

## arguments

```sql
CREATE TABLE arguments(site_id TEXT NOT NULL, position INTEGER NOT NULL, value_id TEXT NOT NULL, parameter_id TEXT, PRIMARY KEY(site_id,position));
```

## returns

```sql
CREATE TABLE returns(id TEXT NOT NULL PRIMARY KEY, function_id TEXT NOT NULL, value_id TEXT, position INTEGER NOT NULL, implicit INTEGER NOT NULL);
```

## edges

```sql
CREATE TABLE edges(source_id TEXT NOT NULL, target_id TEXT NOT NULL, kind TEXT NOT NULL, certainty TEXT NOT NULL, evidence_id TEXT NOT NULL, PRIMARY KEY(source_id,target_id,kind,evidence_id));
```

## dependencies

```sql
CREATE VIEW dependencies AS SELECT source_id AS producer_id,target_id AS consumer_id,kind,certainty,evidence_id FROM edges WHERE kind IN ('value', 'argument', 'result', 'control', 'effect');
```

## coverage

```sql
CREATE TABLE coverage(path TEXT NOT NULL, relation TEXT NOT NULL, complete INTEGER NOT NULL CHECK(complete IN (0,1)), examined INTEGER NOT NULL, omitted INTEGER, PRIMARY KEY(path,relation));
```

## diagnostics

```sql
CREATE TABLE diagnostics(reason TEXT NOT NULL, stage TEXT NOT NULL, relation TEXT NOT NULL, lang TEXT, path TEXT, line INTEGER, col INTEGER, entity_id TEXT, detail TEXT);
```

When an incomplete read leaves files out at the resource limit, its diagnostic ends with `resource_limit_files=N`, the number of such files in the statement's scope. A statement filtered by `path LIKE 'dir/%'` analyzes only the files under dir.

## calls_by_target

```sql
CREATE INDEX calls_by_target ON calls(callee,caller_id);
```

## calls_by_id

```sql
CREATE INDEX calls_by_id ON calls(callee_id,caller_id);
```

## calls_by_owner

```sql
CREATE INDEX calls_by_owner ON calls(caller_id,callee_id);
```

## by_target

```sql
CREATE INDEX by_target ON refs(target_id);
```

## by_consumer

```sql
CREATE INDEX by_consumer ON edges(target_id,kind);
```

## packages_by_name

```sql
CREATE INDEX packages_by_name ON packages(name,role);
```

## exports_by_name

```sql
CREATE INDEX exports_by_name ON exports(module,name);
```

## nodes_by_path

```sql
CREATE INDEX nodes_by_path ON nodes(path,line,col);
```

## definitions_by_name

```sql
CREATE INDEX definitions_by_name ON definitions(qualified_name);
```

## comparison

```sql
CREATE TABLE comparison(base_revision TEXT NOT NULL, head_snapshot TEXT NOT NULL, scope TEXT NOT NULL, complete INTEGER NOT NULL);
```

## changes

```sql
CREATE TABLE changes(change_id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT, line INTEGER, before_id TEXT, after_id TEXT, old_name TEXT, old_path TEXT, old_line INTEGER, match_state TEXT NOT NULL);
```

A modified declaration can carry a `documentation_only` diagnostic. This marks a substitution of ordinary prose in existing Go or Python line comments, with every intervening byte and delimiter unchanged. The location identifies the first changed comment. The comparison remains `modified` and the prose substitution supplies no changed value seed. This observation makes no runtime equivalence claim. Directives, strings, cgo preambles, malformed syntax and unsupported changes receive no such classification. A missing diagnostic says nothing about behavior.

```sql
SELECT x.path, x.name, d.line, d.col
FROM changes x JOIN diagnostics d ON x.change_id=d.entity_id
WHERE d.stage='comparison' AND d.relation='changes'
  AND d.reason='documentation_only';
```

## changed_after

```sql
CREATE INDEX changed_after ON changes(after_id);
```

## changed_before

```sql
CREATE INDEX changed_before ON changes(before_id);
```

## base_calls

```sql
CREATE TABLE base_calls(caller TEXT NOT NULL, callee TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, returned INTEGER CHECK(returned IN (0,1)), site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT NOT NULL, callee_id TEXT NOT NULL, col INTEGER NOT NULL, result_use TEXT NOT NULL, lang TEXT NOT NULL);
```

## base_target

```sql
CREATE INDEX base_target ON base_calls(callee_id);
```

## definition_pairs

```sql
CREATE TABLE definition_pairs(before_id TEXT NOT NULL PRIMARY KEY, after_id TEXT UNIQUE, match_state TEXT NOT NULL);
```

## changed_values

```sql
CREATE TABLE changed_values(change_id TEXT NOT NULL, value_id TEXT NOT NULL, role TEXT NOT NULL, PRIMARY KEY(change_id,value_id,role));
```

## rename_requests

```sql
CREATE TABLE rename_requests(snapshot_id TEXT NOT NULL, definition_id TEXT NOT NULL, new_name TEXT NOT NULL);
```

## retarget_requests

```sql
CREATE TABLE retarget_requests(snapshot_id TEXT NOT NULL, site_id TEXT NOT NULL, expected_callee_id TEXT NOT NULL, replacement_id TEXT NOT NULL);
```

## catalog.investigations

```sql
CREATE TABLE investigations(object_name TEXT NOT NULL PRIMARY KEY, object_type TEXT NOT NULL, generation INTEGER NOT NULL, observed_at TEXT, coverage TEXT NOT NULL, freshness TEXT NOT NULL);
```

## catalog.investigation_sources

```sql
CREATE TABLE investigation_sources(object_name TEXT NOT NULL, root_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, relation TEXT NOT NULL, coverage TEXT NOT NULL, reason TEXT, proof_digest TEXT NOT NULL, PRIMARY KEY(object_name,root_id,snapshot_id,relation));
```

## catalog.edit_capabilities

```sql
CREATE TABLE edit_capabilities(lang TEXT NOT NULL, construct TEXT NOT NULL, operation TEXT NOT NULL, support TEXT NOT NULL, reason TEXT, PRIMARY KEY(lang,construct,operation));
```

## catalog.edit_plans

```sql
CREATE TABLE edit_plans(plan_id TEXT NOT NULL PRIMARY KEY, snapshot_id TEXT NOT NULL, operation TEXT NOT NULL, state TEXT NOT NULL, changed_files INTEGER NOT NULL, digest TEXT, reason TEXT);
```

## catalog.edit_hunks

```sql
CREATE TABLE edit_hunks(plan_id TEXT NOT NULL, ordinal INTEGER NOT NULL, path TEXT NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, evidence_id TEXT, preview TEXT NOT NULL, PRIMARY KEY(plan_id,ordinal));
```
