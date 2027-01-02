# Workspace SQLite schema v1

DDL SHA-256 91fd2cfd6ccc36068ada19c29a935dbe63e4c7148a4579feeb2c82243ccb363f

Generated from [schema.sql](schema.sql). Run `./task codegen:workspace-schema` to regenerate this reference.

Graph relations are read-only virtual tables. Their logical indexes describe planner lookups. SQLite reports virtual declarations in sqlite_master and omits physical graph indexes. Use .schema for the logical declarations.

A graph read requires access to every referenced root. A statement ends with status 3 when something that was left out or could not be resolved may belong to its answer. An empty result without status 3 means that nothing matches. A statement narrows this when it reads one table and joins its conditions with AND: an equality on path, a path prefix, and in calls also an equality on caller_id, callee or callee_id. In every other statement, everything that was left out counts. Coverage describes each file and relation as a whole, so an incomplete row there does not by itself make an answer incomplete. Columns used only by filters or ordering count like projected ones. An unknown call result use affects calls.returned and calls.result_use.

The catalog lists visible tables and views, their sources, coverage and freshness. A saved table reflects a past observation. A view reads live data and reports unevaluated coverage until it runs.

Record relations are read-only virtual tables over host records, one per entry in the relation catalog. The git relations live in each root database. The relations headed records. live in the main schema of the records database. A HIDDEN column is a table-valued argument.

## snapshot

```sql
CREATE TABLE snapshot(schema_version INTEGER NOT NULL, snapshot_id TEXT NOT NULL PRIMARY KEY, root TEXT NOT NULL, generated_at TEXT, refreshing INTEGER);
```

## capabilities

```sql
CREATE TABLE capabilities(lang TEXT NOT NULL, relation TEXT NOT NULL, construct TEXT NOT NULL, support TEXT NOT NULL CHECK(support IN ('supported', 'partial', 'inapplicable')), reason TEXT, PRIMARY KEY(lang,relation,construct));
```

## files

```sql
CREATE TABLE files(path TEXT NOT NULL PRIMARY KEY, lang TEXT NOT NULL, digest TEXT NOT NULL, content TEXT);
```

## lines

```sql
CREATE TABLE lines(path TEXT NOT NULL, line INTEGER NOT NULL, text TEXT NOT NULL, file_version TEXT NOT NULL, PRIMARY KEY(path,line));
```

## nodes

```sql
CREATE TABLE nodes(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, parent_id TEXT, lang TEXT NOT NULL);
```

## definitions

```sql
CREATE TABLE definitions(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, lang TEXT NOT NULL, body TEXT, file_version TEXT);
```

## refs

```sql
CREATE TABLE refs(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, target_id TEXT, enclosing_symbol_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, resolution TEXT NOT NULL);
```

## imports

```sql
CREATE TABLE imports(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, module TEXT NOT NULL, name TEXT NOT NULL, local_name TEXT, target_path TEXT, package_id TEXT, resolution TEXT NOT NULL);
```

module is the imported module and name the imported member, empty when the module itself is imported. For Go, JavaScript and TypeScript, module is the text of the import. For other languages its parts are joined by dots, and in Rust and Cairo a path into another package begins with the name of that package. local_name is the name the import has in its file. It is NULL when the import binds none, and for a Go import without an alias whose package is not in this project. package_id is the requires row of packages that decides the import.

## packages

```sql
CREATE TABLE packages(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, role TEXT NOT NULL, ecosystem TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL, local_path TEXT);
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
CREATE TABLE diagnostics(reason TEXT NOT NULL, stage TEXT NOT NULL, relation TEXT NOT NULL, lang TEXT, path TEXT, line INTEGER, col INTEGER, entity_id TEXT, detail TEXT, sites INTEGER NOT NULL);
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

## calls_by_caller

```sql
CREATE INDEX calls_by_caller ON calls(caller_id,callee_id);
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

## git_commits

```sql
CREATE TABLE git_commits(root_id TEXT NOT NULL, sha TEXT NOT NULL, author_time TEXT NOT NULL, commit_time TEXT NOT NULL, subject TEXT NOT NULL, parent_count INTEGER NOT NULL, first_parent TEXT, PRIMARY KEY(root_id,sha));
```

## git_commit_files

```sql
CREATE TABLE git_commit_files(root_id TEXT NOT NULL, sha TEXT NOT NULL, path TEXT NOT NULL, status TEXT NOT NULL, old_path TEXT, added INTEGER, deleted INTEGER, PRIMARY KEY(root_id,sha,path));
```

## git_refs

```sql
CREATE TABLE git_refs(root_id TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('head', 'branch', 'remote', 'tag')), sha TEXT NOT NULL, is_head INTEGER NOT NULL, PRIMARY KEY(root_id,name));
```

## git_status

```sql
CREATE TABLE git_status(root_id TEXT NOT NULL, path TEXT NOT NULL, index_status TEXT NOT NULL, worktree_status TEXT NOT NULL, has_editor_draft INTEGER NOT NULL, PRIMARY KEY(root_id,path));
```

## observed_files

```sql
CREATE TABLE observed_files(root_id TEXT NOT NULL, path TEXT NOT NULL, kind TEXT NOT NULL, size INTEGER, mode TEXT, content_sha256 TEXT, PRIMARY KEY(root_id,path));
```

## git_worktree

```sql
CREATE TABLE git_worktree(branch TEXT NOT NULL, base_branch TEXT NOT NULL, ahead_of_base INTEGER NOT NULL, behind_base INTEGER NOT NULL);
```

## scan_passes

```sql
CREATE TABLE scan_passes(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('running', 'settled')), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
```

## scan_runs

```sql
CREATE TABLE scan_runs(scan_id TEXT NOT NULL PRIMARY KEY, pass_id TEXT, scanner TEXT NOT NULL, root_id TEXT, canonical_path TEXT, state TEXT NOT NULL CHECK(state IN ('pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded')), coverage_state TEXT CHECK(coverage_state IN ('complete', 'bounded', 'partial', 'unavailable')), fingerprint_scheme TEXT NOT NULL, target_kind TEXT, target_paths TEXT, deleted_paths TEXT, categories TEXT, scan_scope TEXT, finding_set_id TEXT, execution_fingerprint TEXT, source_capture_quality TEXT, source_admission_mode TEXT, findings_stored INTEGER, findings_merged INTEGER, failure_code TEXT, error TEXT, head_sha TEXT, source_snapshot_id TEXT, replacement_scan_id TEXT, workflow_run_id TEXT, delegation_id TEXT, session_id TEXT, trigger TEXT, detail_pruned_at TEXT, long_running_at TEXT, created_at TEXT, started_at TEXT, completed_at TEXT);
```

## scan_findings

```sql
CREATE TABLE scan_findings(fingerprint TEXT NOT NULL, scan_id TEXT NOT NULL, scanner TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('sast', 'secret', 'sca', 'container', 'iac', 'license', 'custom')), rule_id TEXT NOT NULL, code TEXT, advisory_id TEXT, ecosystem TEXT, package_name TEXT, package_version TEXT, level TEXT NOT NULL, severity TEXT NOT NULL CHECK(severity IN ('critical', 'high', 'medium', 'low', 'info', 'unknown')), severity_rank INTEGER NOT NULL, state TEXT NOT NULL, root_id TEXT, path TEXT, line INTEGER, start_column INTEGER, end_line INTEGER, end_column INTEGER, artifact_digest TEXT, artifact_current INTEGER CHECK(artifact_current IN (0,1)), scan_revision TEXT, dataflow TEXT, summary TEXT NOT NULL, introduced_at TEXT, introduced_scan_id TEXT, fixed_at TEXT, PRIMARY KEY(scan_id,fingerprint));
```

## finding_requirements

```sql
CREATE TABLE finding_requirements(scan_id TEXT NOT NULL, fingerprint TEXT NOT NULL, requirement TEXT NOT NULL, version TEXT NOT NULL, PRIMARY KEY(scan_id,fingerprint,requirement,version));
```

## scan_groups

```sql
CREATE TABLE scan_groups(group_id TEXT NOT NULL PRIMARY KEY, scan_id TEXT NOT NULL, rule_id TEXT NOT NULL, kind TEXT CHECK(kind IN ('sast', 'secret', 'sca', 'container', 'iac', 'license', 'custom')), scanner TEXT, level TEXT, message TEXT, state TEXT NOT NULL, finding_count INTEGER NOT NULL, location_count INTEGER NOT NULL, advisory_id TEXT, inventory_revision TEXT);
```

## scan_coverage

```sql
CREATE TABLE scan_coverage(scan_id TEXT NOT NULL, scanner TEXT NOT NULL, path TEXT, line INTEGER, start_column INTEGER, warning_kind TEXT NOT NULL, construct TEXT, rule_id TEXT, detail TEXT);
```

## scan_totals

```sql
CREATE TABLE scan_totals(root_id TEXT NOT NULL, severity TEXT CHECK(severity IN ('critical', 'high', 'medium', 'low', 'info', 'unknown')), state TEXT CHECK(state IN ('pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded')), finding_count INTEGER NOT NULL, scanner TEXT, pass_phase TEXT, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, scan_id TEXT HIDDEN);
```

## scan_totals_for_pass

```sql
CREATE TABLE scan_totals_for_pass(root_id TEXT NOT NULL, scan_id TEXT NOT NULL, severity TEXT CHECK(severity IN ('critical', 'high', 'medium', 'low', 'info', 'unknown')), state TEXT CHECK(state IN ('pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded')), finding_count INTEGER NOT NULL, scanner TEXT, pass_phase TEXT, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, pass_id TEXT HIDDEN);
```

## scan_comparison

```sql
CREATE TABLE scan_comparison(root_id TEXT NOT NULL, change_kind TEXT NOT NULL CHECK(change_kind IN ('new', 'resolved', 'persisted')), fingerprint TEXT NOT NULL, severity TEXT NOT NULL CHECK(severity IN ('critical', 'high', 'medium', 'low', 'info', 'unknown')), rule_id TEXT NOT NULL, path TEXT, line INTEGER, baseline_scan_id TEXT NOT NULL, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, new_scan_id TEXT HIDDEN, old_scan_id TEXT HIDDEN);
```

## scan_current_assessment

```sql
CREATE TABLE scan_current_assessment(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('running', 'settled')), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
```

## scan_latest_attempt

```sql
CREATE TABLE scan_latest_attempt(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('running', 'settled')), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
```

## scan_accounting

```sql
CREATE TABLE scan_accounting(root_id TEXT NOT NULL, group_id TEXT NOT NULL, status TEXT NOT NULL, selected INTEGER NOT NULL, candidate INTEGER NOT NULL, locationless INTEGER NOT NULL, mixed_locations INTEGER NOT NULL, workflow_revision TEXT, candidate_state TEXT NOT NULL CHECK(candidate_state IN ('absent', 'draft', 'invalid', 'unavailable')) /* the verdict submitted and not accepted: absent when none waits for a repair, draft when candidate
  marks its groups, invalid when a defect keeps them unmarked, unavailable when the chat no longer
  holds it */, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, selector TEXT HIDDEN, inventory_revision TEXT HIDDEN);
```

## source_files

```sql
CREATE TABLE source_files(root_id TEXT NOT NULL, path TEXT NOT NULL, branch TEXT, current_version_id TEXT, head_version_id TEXT, baseline_version_id TEXT, tip_state TEXT CHECK(tip_state IN ('content', 'directory', 'link', 'absent', 'unresolved')), tip_sha256_12 TEXT, head_path TEXT, baseline_path TEXT, last_actor TEXT, change_count INTEGER NOT NULL, unrecorded INTEGER NOT NULL, settled INTEGER NOT NULL, PRIMARY KEY(root_id,path));
```

## source_changes

```sql
CREATE TABLE source_changes(seq INTEGER NOT NULL, epoch TEXT NOT NULL, root_id TEXT, path TEXT NOT NULL, actor TEXT NOT NULL, effect_kind TEXT NOT NULL CHECK(effect_kind IN ('write', 'create', 'rename', 'delete')), change_class TEXT NOT NULL, detail TEXT, turn INTEGER, tool TEXT, cause TEXT, from_path TEXT, git_kind TEXT, git_from_ref TEXT, git_to_ref TEXT, git_from_commit TEXT, git_to_commit TEXT, git_detail TEXT, during_your_command INTEGER NOT NULL, version_id TEXT, parent_version_id TEXT, version_path TEXT, parent_version_path TEXT, worker_id TEXT, timestamp TEXT NOT NULL, PRIMARY KEY(epoch,seq));
```

## source_lines

```sql
CREATE TABLE source_lines(root_id TEXT NOT NULL, path TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, actor TEXT NOT NULL, detail TEXT, turn INTEGER, at TEXT, PRIMARY KEY(root_id,path,start_line));
```

## source_diff

```sql
CREATE TABLE source_diff(hunk INTEGER NOT NULL, old_line INTEGER, new_line INTEGER, op TEXT NOT NULL, actor TEXT, text TEXT NOT NULL, path TEXT HIDDEN, base_version_id TEXT HIDDEN, head_version_id TEXT HIDDEN);
```

## catalog.investigations

```sql
CREATE TABLE investigations(object_name TEXT NOT NULL PRIMARY KEY, object_type TEXT NOT NULL, generation INTEGER NOT NULL, observed_at TEXT, coverage TEXT NOT NULL, freshness TEXT NOT NULL);
```

## catalog.investigation_sources

```sql
CREATE TABLE investigation_sources(object_name TEXT NOT NULL, root_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, relation TEXT NOT NULL, coverage TEXT NOT NULL, reason TEXT, proof_digest TEXT NOT NULL, PRIMARY KEY(object_name,root_id,snapshot_id,relation));
```

## records.messages

```sql
CREATE TABLE messages(message_id TEXT NOT NULL PRIMARY KEY, ord INTEGER NOT NULL, role TEXT NOT NULL CHECK(role IN ('user', 'assistant', 'tool', 'system')), kind TEXT CHECK(kind IN ('workflow_boundary', 'progress_complete', 'progress_update', 'workflow_feedback', 'workflow_explain', 'draft', 'index_warming', 'superseded', 'blueprint', 'agent_note', 'completion_report', 'iteration_cap_closeout', 'host_kick', 'coordinator_guidance', 'host_nudge', 'standing_watch_prompt', 'host_loop_wake', 'host_secret_redaction_notice', 'user_continuation', 'worker_assignment', 'worker_card', 'worker_continuation', 'worker_decision_answer', 'person_decision', 'closeout_blocked', 'prompt_not_restored')), worker_id TEXT, created_at TEXT NOT NULL, source_seq INTEGER NOT NULL, body TEXT NOT NULL);
```

## records.message_parts

```sql
CREATE TABLE message_parts(message_id TEXT NOT NULL, part_ord INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('text', 'tool_result', 'handle', 'content', 'tool_call')), tool TEXT, tool_call_id TEXT, handle_id TEXT, arguments TEXT, body TEXT, source_seq INTEGER NOT NULL, PRIMARY KEY(message_id,part_ord));
```

## records.observations

```sql
CREATE TABLE observations(handle_id TEXT NOT NULL, session_id TEXT NOT NULL, message_id TEXT, worker_id TEXT, agent_type TEXT, leg_id TEXT, run_id TEXT, tool TEXT NOT NULL, kind TEXT NOT NULL, shape TEXT, root_id TEXT, path TEXT, line INTEGER, end_line INTEGER, url TEXT, status TEXT NOT NULL, exit_code INTEGER, rejection_code TEXT, untrusted INTEGER NOT NULL, trust TEXT, verified INTEGER NOT NULL, resolution TEXT NOT NULL, line_count INTEGER NOT NULL, complete INTEGER NOT NULL, snippet TEXT, created_at TEXT NOT NULL, scope TEXT HIDDEN, PRIMARY KEY(session_id,handle_id));
```

## records.observation_lines

```sql
CREATE TABLE observation_lines(handle_id TEXT NOT NULL, session_id TEXT NOT NULL /* each session numbers its own handles; the lines of this one come first */, line_no INTEGER NOT NULL /* skips the lines a result left out */, stream TEXT /* stdout or stderr; the lines of stderr follow those of stdout */, text TEXT NOT NULL, scope TEXT HIDDEN, PRIMARY KEY(session_id,handle_id,line_no));
```

## records.search

```sql
CREATE TABLE search(rank INTEGER NOT NULL PRIMARY KEY /* 1 is the best match */, kind TEXT NOT NULL, handle_id TEXT, message_id TEXT, session_id TEXT NOT NULL, worker_id TEXT, tool TEXT, path TEXT, url TEXT, snippet TEXT, created_at TEXT, query TEXT HIDDEN /* words that must all occur, a "phrase" in double quotes, OR and NOT in capitals */, scope TEXT HIDDEN /* this chat and its workers; a coordinator can say 'project' or 'all' */);
```

## records.process_details

```sql
CREATE TABLE process_details(id TEXT NOT NULL PRIMARY KEY, incarnation TEXT NOT NULL /* the run of the app that started it */, mode TEXT NOT NULL, command TEXT NOT NULL, exit_code INTEGER, signal TEXT, refusals INTEGER /* refusals, without those by the Linux kernel itself, such as refused reads; NULL when not all were counted */, reason TEXT /* why it ended; end_unknown means its end was not recorded */, failure TEXT, started_at TEXT NOT NULL, ended_at TEXT /* NULL while it runs, and when reason is end_unknown */, quiet_ms INTEGER /* milliseconds since the program last wrote output, counted on after its end; compare with >= to wait for quiet */);
```

## records.output

```sql
CREATE TABLE output(seq INTEGER NOT NULL /* order across tasks within one epoch; read on with this epoch and seq > the last one seen, from seq > 0 */, epoch TEXT NOT NULL /* one run of the app; seq starts again in the next */, task_id TEXT NOT NULL, "offset" INTEGER NOT NULL /* first byte in the task's whole output */, end_offset INTEGER NOT NULL /* the byte after the last */, text TEXT NOT NULL, PRIMARY KEY(task_id,epoch,"offset"));
```

## records.network

```sql
CREATE TABLE network(task_id TEXT NOT NULL, host TEXT NOT NULL, port INTEGER NOT NULL, transport TEXT NOT NULL, request_method TEXT NOT NULL, request_path TEXT NOT NULL, response_status INTEGER, outcome TEXT, allowed INTEGER NOT NULL /* 1 when policy allowed the dial; says nothing about the reply */, inherited INTEGER NOT NULL, attempts INTEGER NOT NULL, dial_error TEXT, rule_pack TEXT, rule_id TEXT, rule_title TEXT, PRIMARY KEY(task_id,host,port,transport,request_method,request_path,allowed,inherited));
```

## records.confinement

```sql
CREATE TABLE confinement(task_id TEXT NOT NULL PRIMARY KEY, confined INTEGER NOT NULL, host_execution INTEGER NOT NULL, network_mode TEXT, network_posture TEXT, boundary_refusal TEXT /* 'subject' when a refused destination in network explains the failure; NULL does not rule out a refused file */, socks_proxy INTEGER NOT NULL /* 1 when the program's environment names the app's proxy */, process_control INTEGER NOT NULL, credential_store INTEGER NOT NULL, local_listen INTEGER NOT NULL, local_listen_ports TEXT, loopback_connect INTEGER NOT NULL, loopback_connect_ports TEXT, remote_package_environment TEXT, remote_package_hosts TEXT, remote_package_read_paths TEXT, settled_processes INTEGER NOT NULL, sandbox_refusals_omitted INTEGER /* NULL when not all were counted */, refusal_witness TEXT /* incomplete or unavailable when sandbox_refusals may lack some; always incomplete on Linux */);
```

## records.sandbox_refusals

```sql
CREATE TABLE sandbox_refusals(task_id TEXT NOT NULL, operation TEXT NOT NULL, target TEXT NOT NULL /* refusals by the Linux kernel itself, such as refused reads, are not listed */, process TEXT NOT NULL, count INTEGER NOT NULL, recovery TEXT NOT NULL, "grant" TEXT, layer TEXT, peer_refusal TEXT NOT NULL, own_socket_reference TEXT, PRIMARY KEY(task_id,operation,target,process,peer_refusal));
```

## records.workers

```sql
CREATE TABLE workers(worker_id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, agent_type TEXT, role TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('planned', 'waiting', 'working', 'asking', 'delivered', 'idle', 'failed', 'recovering', 'closed')), reason TEXT, workspace_state TEXT CHECK(workspace_state IN ('shared', 'retained', 'preparing', 'refreshed', 'reset', 'recovering', 'unreadable')), about TEXT, parked_reason TEXT, parked_until TEXT, latest_task_id TEXT, child_session_id TEXT, blueprint_path TEXT, unread_messages INTEGER NOT NULL, replies_waiting INTEGER NOT NULL, results_ahead INTEGER NOT NULL, brief TEXT, scope TEXT, files TEXT, after_workers TEXT, review_of TEXT, shared_context TEXT, workflow_work_id TEXT, stop TEXT, stop_reason TEXT, outcome TEXT, round INTEGER, attention_rank INTEGER, started_at TEXT, updated_at TEXT, ended_at TEXT);
```

## records.worker_rounds

```sql
CREATE TABLE worker_rounds(worker_id TEXT NOT NULL, round INTEGER, seq INTEGER, agent_type TEXT, scope_mode TEXT CHECK(scope_mode IN ('read', 'write')), from_actor TEXT, text TEXT, settled INTEGER, changed INTEGER, overlay_id TEXT, needs_reply INTEGER NOT NULL, reply_to TEXT /* JSON array of answered seq, NULL for none; answers 4: EXISTS (SELECT 1 FROM json_each(reply_to) WHERE value=4) */, reply_state TEXT CHECK(reply_state IN ('waiting', 'answered', 'ended')), unread INTEGER, read_at TEXT, read_state TEXT CHECK(read_state IN ('read', 'unread', 'blocked')), opened_round INTEGER, started_by TEXT CHECK(started_by IN ('dispatch', 'instruction', 'continuation')), next_round INTEGER, next_refused TEXT CHECK(next_refused IN ('spend_limit', 'workflow_stopped', 'approval_withdrawn', 'results_waiting', 'result_unsealed', 'write_overlap', 'coordination_profile_required', 'instructions_unreadable')), result_handle TEXT, decide_with TEXT /* JSON array of the relations that still take this result: landings, rejections, shelvings */, created_at TEXT NOT NULL, PRIMARY KEY(worker_id,round,seq));
```

## records.notes

```sql
CREATE TABLE notes(note_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, seq INTEGER, round INTEGER, text TEXT NOT NULL, needs_reply INTEGER NOT NULL CHECK(needs_reply IN (0,1)), reply_to TEXT /* JSON array of the numbers it answers */, created_at TEXT);
```

## records.instructions

```sql
CREATE TABLE instructions(instruction_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, text TEXT NOT NULL, goal TEXT /* a new standing goal, only when the goal changes */, agent_type TEXT /* another agent for the next round */, seq INTEGER, outcome TEXT CHECK(outcome IN ('queued', 'started')), round INTEGER, job_id TEXT, created_at TEXT);
```

## records.worker_reports

```sql
CREATE TABLE worker_reports(task_id TEXT NOT NULL PRIMARY KEY, leg_status TEXT NOT NULL, declared_leg_status TEXT CHECK(declared_leg_status IN ('complete', 'partial', 'blocked')), report_evaluated INTEGER NOT NULL, hint_code TEXT, brief TEXT, suggested_next_task TEXT, objectives_met TEXT, remaining_risk TEXT, findings TEXT, finding_dispositions TEXT, coverage_gaps TEXT, coverage_review TEXT, cited_urls TEXT, cited_results TEXT, evidence_obligations TEXT, verification TEXT, grounding TEXT, policy_feedback TEXT, workspace_dirty INTEGER, survey_tools TEXT, receipt_count INTEGER, failure TEXT, error TEXT);
```

## records.deliveries

```sql
CREATE TABLE deliveries(task_id TEXT NOT NULL PRIMARY KEY, leg_status TEXT NOT NULL, summary TEXT NOT NULL /* the result itself; the coordinator receives this row, not the text of your replies */, findings TEXT, coverage_gaps TEXT, coverage_review TEXT, verification TEXT, cited_urls TEXT, cited_results TEXT, objectives_met TEXT, remaining_risk TEXT, suggested_next_task TEXT, delivered_at TEXT NOT NULL);
```

## records.worker_paths

```sql
CREATE TABLE worker_paths(task_id TEXT NOT NULL, root_id TEXT, path TEXT NOT NULL /* Parent folders created along the way are not listed separately. */, kind TEXT NOT NULL CHECK(kind IN ('scope', 'file', 'read', 'touched', 'reported')), PRIMARY KEY(task_id,root_id,path,kind));
```

## records.path_reservations

```sql
CREATE TABLE path_reservations(path TEXT NOT NULL, root_id TEXT, task_id TEXT NOT NULL, leg_label TEXT, PRIMARY KEY(path,task_id));
```

## records.overlay_paths

```sql
CREATE TABLE overlay_paths(overlay_id TEXT NOT NULL, worker_id TEXT NOT NULL, root_id TEXT NOT NULL, path TEXT NOT NULL, change_kind TEXT NOT NULL, complete INTEGER NOT NULL, PRIMARY KEY(overlay_id,root_id,path));
```

## records.result_changes

```sql
CREATE TABLE result_changes(overlay_id TEXT NOT NULL, path TEXT NOT NULL, status TEXT NOT NULL /* what landing would do with the path now; clean lands as it is */, reason TEXT, hunk_count INTEGER, conflict_tier TEXT, overlapping_results TEXT /* JSON array of the results that change it too */, worker_delta TEXT /* the lines that the worker changed; NULL where there is no text to compare */, project_delta TEXT /* in a conflict, the lines that the project changed meanwhile */, base TEXT, project TEXT, worker TEXT /* the three texts of a conflict */, resolution TEXT /* JSON, an element that landings.resolutions takes */, PRIMARY KEY(overlay_id,path));
```

## records.landings

```sql
CREATE TABLE landings(landing_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, resolutions TEXT, dropped_paths TEXT, outcome TEXT NOT NULL /* requested until the command ends, then landed, conflicts, refused or interrupted */, code TEXT, conflicting_paths TEXT /* JSON array; result_changes holds each conflict */, report TEXT /* JSON, what the landing did path by path */, requested_at TEXT NOT NULL, settled_at TEXT);
```

## records.rejections

```sql
CREATE TABLE rejections(rejection_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, reason TEXT, outcome TEXT NOT NULL /* requested until the command ends, then rejected, refused or interrupted */, code TEXT, report TEXT /* JSON, with the results built on this one that went with it */, requested_at TEXT NOT NULL, settled_at TEXT);
```

## records.shelvings

```sql
CREATE TABLE shelvings(shelving_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, reason TEXT NOT NULL, outcome TEXT NOT NULL /* requested until the command ends, then shelved, refused or interrupted */, code TEXT, report TEXT /* JSON */, requested_at TEXT NOT NULL, settled_at TEXT);
```

## records.shared_findings

```sql
CREATE TABLE shared_findings(finding_id TEXT NOT NULL PRIMARY KEY, seq INTEGER NOT NULL, agent TEXT, summary TEXT NOT NULL, body TEXT, ref TEXT NOT NULL, created_at TEXT NOT NULL);
```

## records.review_runs

```sql
CREATE TABLE review_runs(run_id TEXT NOT NULL PRIMARY KEY, phase TEXT NOT NULL, revision TEXT, work_ids TEXT, questions TEXT, review_prerequisite TEXT);
```

## records.review_assignments

```sql
CREATE TABLE review_assignments(assignment_id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, work_id TEXT, agent TEXT, purpose TEXT, job_status TEXT, revision TEXT, predecessor_job_ids TEXT);
```

## records.review_subjects

```sql
CREATE TABLE review_subjects(assignment_id TEXT NOT NULL PRIMARY KEY, purpose TEXT, coverage_required INTEGER, revision TEXT, facts TEXT, candidate TEXT, subject TEXT NOT NULL);
```

## records.scan_status

```sql
CREATE TABLE scan_status(pass_id TEXT NOT NULL, started_at TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('running', 'settled')), complete INTEGER NOT NULL CHECK(complete IN (0,1)), current_assessment INTEGER NOT NULL CHECK(current_assessment IN (0,1)), latest_attempt INTEGER NOT NULL CHECK(latest_attempt IN (0,1)), severity TEXT NOT NULL CHECK(severity IN ('critical', 'high', 'medium', 'low', 'info', 'unknown')), open_count INTEGER, PRIMARY KEY(pass_id,severity));
```

## records.host_resources

```sql
CREATE TABLE host_resources(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('available', 'unavailable', 'unknown')), host_support TEXT NOT NULL, connection_mode TEXT NOT NULL, access_policy TEXT NOT NULL, required_grant TEXT);
```

## records.sandbox_roots

```sql
CREATE TABLE sandbox_roots(path TEXT NOT NULL /* what the sandbox was opened for; other paths may be readable too */, access TEXT NOT NULL, source TEXT NOT NULL, PRIMARY KEY(path,access));
```

## records.grants

```sql
CREATE TABLE grants(name TEXT NOT NULL PRIMARY KEY, state TEXT NOT NULL CHECK(state IN ('granted', 'requestable', 'denied', 'unsupported')) /* for a command; a rule may still refuse the target of a requestable one */, scope TEXT, ask_required INTEGER /* NULL when it depends on the target */);
```

## records.processes

```sql
CREATE TABLE processes(pid INTEGER NOT NULL /* only what this session started, unless the call requests process_control */, incarnation TEXT NOT NULL /* tells this process from others that had its pid */, ppid INTEGER NOT NULL, name TEXT NOT NULL, state TEXT, owned INTEGER /* NULL when the host hides what started it */, job_id TEXT, started_at TEXT, cpu_ms INTEGER, resident_bytes INTEGER, captured_at TEXT NOT NULL, PRIMARY KEY(pid,incarnation));
```

## records.listening_ports

```sql
CREATE TABLE listening_ports(port INTEGER NOT NULL /* only this session's, unless the call requests process_control; no row does not mean it is free */, protocol TEXT NOT NULL, address TEXT NOT NULL, pid INTEGER, incarnation TEXT, owned INTEGER, job_id TEXT, captured_at TEXT NOT NULL, PRIMARY KEY(port,protocol,address,pid));
```

## records.system_info

```sql
CREATE TABLE system_info(os TEXT NOT NULL, arch TEXT, os_version TEXT, cpu_count INTEGER, memory_bytes INTEGER);
```

## records.command_results

```sql
CREATE TABLE command_results(rerun_key TEXT NOT NULL PRIMARY KEY, command TEXT NOT NULL, exit_status INTEGER, stdout_digest TEXT, stderr_digest TEXT, run_outcome TEXT, runs INTEGER NOT NULL, observed_at TEXT);
```

## records.endpoint_readiness

```sql
CREATE TABLE endpoint_readiness(target TEXT NOT NULL /* an http or https URL, or HOST:PORT on this machine; it is asked only while a wait or subscribe names it with = */, protocol TEXT NOT NULL /* http or tcp */, method TEXT NOT NULL /* GET or HEAD, GET unless the query names one; empty for tcp */, probe_generation TEXT NOT NULL, ready INTEGER NOT NULL /* 1 when a connection was accepted, and for http when status is 200 to 399 */, status INTEGER, observed_at TEXT, PRIMARY KEY(target,protocol,method,probe_generation));
```

## records.coverage

```sql
CREATE TABLE coverage(relation TEXT NOT NULL, reason TEXT NOT NULL, subject TEXT, count INTEGER NOT NULL /* how much is missing; 1 when the number is not known */);
```

## records.costs

```sql
CREATE TABLE costs(part TEXT NOT NULL PRIMARY KEY, estimated_nano_usd INTEGER NOT NULL, prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, cache_savings_nano_usd INTEGER, cache_unpriced_tokens INTEGER, task_count INTEGER, estimate_coverage TEXT, unpriced_tokens INTEGER, unknown_calls INTEGER, unknown_charged_calls INTEGER, host_measured_tokens INTEGER);
```

## records.cost_pricing

```sql
CREATE TABLE cost_pricing(source TEXT NOT NULL PRIMARY KEY, priced_at TEXT);
```

## records.workflows

```sql
CREATE TABLE workflows(id TEXT NOT NULL, source TEXT NOT NULL, version TEXT, name TEXT, summary TEXT, trigger TEXT, topology TEXT, initial_posture TEXT, requires_agent INTEGER, requires_repo INTEGER, supports_blueprints INTEGER, report_enabled INTEGER, phases TEXT, presets TEXT, request TEXT, parameters TEXT, PRIMARY KEY(source,id));
```

## records.workflow_run_details

```sql
CREATE TABLE workflow_run_details(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, current_phase TEXT, parent_run_id TEXT, revision INTEGER NOT NULL, pause_reason TEXT, attach_policy TEXT, blueprint_path TEXT, start_message_id TEXT, end_message_id TEXT, failure_code TEXT, failure_phase TEXT, failure_stage TEXT, failure_retryable INTEGER, failure_message TEXT);
```

## records.workflow_phases

```sql
CREATE TABLE workflow_phases(run_id TEXT NOT NULL, phase_id TEXT NOT NULL, ordinal INTEGER NOT NULL, is_current INTEGER NOT NULL, terminal INTEGER NOT NULL, next_phase TEXT, human_approval INTEGER NOT NULL, advances_automatically INTEGER NOT NULL, PRIMARY KEY(run_id,phase_id));
```

## records.fanout_legs

```sql
CREATE TABLE fanout_legs(id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, phase_id TEXT NOT NULL, workflow_work_id TEXT NOT NULL, agent_type TEXT NOT NULL, subject TEXT NOT NULL, prompt TEXT NOT NULL, done_when TEXT, scope TEXT, rationale TEXT, threat_model TEXT);
```

## records.phase_exits

```sql
CREATE TABLE phase_exits(id TEXT NOT NULL PRIMARY KEY, transition_id TEXT);
```

## records.verdicts

```sql
CREATE TABLE verdicts(id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, phase_id TEXT NOT NULL, verdict TEXT NOT NULL, cited_evidence TEXT, cited_urls TEXT, outcome TEXT, attempt INTEGER);
```

## records.workflow_compositions

```sql
CREATE TABLE workflow_compositions(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, name TEXT, manifest TEXT, template_id TEXT, params TEXT, check_only INTEGER, effective_summary TEXT);
```

## records.workflow_saves

```sql
CREATE TABLE workflow_saves(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, trigger_label TEXT);
```

## records.workflow_proposals

```sql
CREATE TABLE workflow_proposals(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL);
```

## records.blueprint_plans

```sql
CREATE TABLE blueprint_plans(id TEXT NOT NULL PRIMARY KEY, blueprint_path TEXT NOT NULL);
```

## records.secrets

```sql
CREATE TABLE secrets(reference TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, variable TEXT, purpose TEXT, scope TEXT NOT NULL CHECK(scope IN ('chat', 'project')), chat_title TEXT, chat_deleted INTEGER NOT NULL, origin TEXT NOT NULL CHECK(origin IN ('generated', 'ask_user_response', 'detected', 'file_marked', 'composer_marked', 'settings_entered', 'cookie_jar', 'token_jar')), custody TEXT, format TEXT CHECK(format IN ('base64url', 'hex', 'alphanumeric')), entropy_bits INTEGER, state TEXT NOT NULL, version INTEGER NOT NULL, created_at TEXT NOT NULL, agent_use_ends_at TEXT, value_replaced_at TEXT, last_used_at TEXT, use_count INTEGER NOT NULL, last_revealed_at TEXT, reveal_count INTEGER NOT NULL);
```

## records.tasks

```sql
CREATE TABLE tasks(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, state TEXT NOT NULL, sub_state TEXT, outcome TEXT, result_ref TEXT, accounted INTEGER, carries_on INTEGER, started_seq INTEGER, settled_seq INTEGER, running_ms INTEGER);
```

## records.events

```sql
CREATE TABLE events(seq INTEGER NOT NULL, epoch TEXT NOT NULL, kind TEXT NOT NULL, task_id TEXT, requirement_id TEXT, task_outcome TEXT, requirement_state TEXT, PRIMARY KEY(epoch,seq));
```

## records.requirements

```sql
CREATE TABLE requirements(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, parent_id TEXT, subject TEXT, state TEXT NOT NULL, reason TEXT, same_content INTEGER);
```

## records.plan

```sql
CREATE TABLE plan(id INTEGER NOT NULL PRIMARY KEY, label TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending', 'done', 'na', 'optional')), position INTEGER);
```

## records.plan_checks

```sql
CREATE TABLE plan_checks(id INTEGER NOT NULL PRIMARY KEY, plan_id INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('page_count', 'transition', 'suite', 'exit_status')), artifact_kind TEXT NOT NULL CHECK(artifact_kind IN ('file', 'source_tree', 'deployment')), artifact_identity TEXT NOT NULL, artifact_version TEXT NOT NULL, selector TEXT, checker TEXT, action_selector TEXT, expected TEXT, minimum INTEGER, maximum INTEGER, superseded_by INTEGER, decision TEXT NOT NULL DEFAULT 'unverified' CHECK(decision IN ('verified', 'failed', 'unverified', 'skipped')), reason TEXT, receipt_id TEXT, same_content INTEGER);
```

## records.result_acknowledgements

```sql
CREATE TABLE result_acknowledgements(result_ref TEXT NOT NULL PRIMARY KEY);
```

## records.worker_details

```sql
CREATE TABLE worker_details(id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, worker TEXT NOT NULL, round INTEGER, brief TEXT, review_of TEXT, root_id TEXT, workflow_run_id TEXT, workflow_phase TEXT, workflow_work_id TEXT, spawn_reason TEXT, execution_target TEXT CHECK(execution_target IN ('local', 'runner')), disposition TEXT, shelve_reason TEXT, turns INTEGER, tool_calls INTEGER, started_at TEXT, completed_at TEXT);
```

## records.scan_details

```sql
CREATE TABLE scan_details(id TEXT NOT NULL PRIMARY KEY, categories TEXT, finding_count INTEGER);
```

## records.scan_requests

```sql
CREATE TABLE scan_requests(request_id TEXT NOT NULL PRIMARY KEY, categories TEXT /* JSON array of categories; every category when left out */, paths TEXT /* JSON array of files and folders; left out, a coordinator scans its whole folder as one pass and a
  worker its own copy */, state TEXT CHECK(state IN ('requested', 'started', 'settled', 'failed')) /* settled once every scan that it started has ended, in whatever way; failed when not all of it started */, pass_id TEXT /* the pass of a whole folder */, scan_ids TEXT /* JSON array of scan_runs.scan_id; the scanners of a pass join as they start */, selection_fault TEXT /* why the last known scanners ran: the selection of the project could not be read */, error TEXT /* why not all of it started */, created_at TEXT);
```

## records.verification_details

```sql
CREATE TABLE verification_details(id TEXT NOT NULL PRIMARY KEY, check_id INTEGER NOT NULL, tool_call_id TEXT, disposition TEXT, exit_status INTEGER, receipt_id TEXT, method TEXT, executed INTEGER, observed TEXT, count INTEGER, decision TEXT, reason TEXT, refusal_code TEXT, note TEXT, same_content INTEGER);
```

## records.decision_requests

```sql
CREATE TABLE decision_requests(request_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT, worker TEXT, round INTEGER, question TEXT NOT NULL, options TEXT /* JSON array of two or more texts; NULL asks an open question */, blocker_class TEXT CHECK(blocker_class IN ('decision', 'checkpoint', 'sandbox')) /* who must decide: checkpoint is for the user, sandbox is a boundary of this host; decision when left out */, artifacts TEXT /* JSON array of up to 4 image UUIDs; two or more are choices */, retry_of TEXT, state TEXT CHECK(state IN ('waiting', 'answered', 'withdrawn')), created_at TEXT, answered_at TEXT);
```

## records.decision_answers

```sql
CREATE TABLE decision_answers(request_id TEXT NOT NULL PRIMARY KEY, answer TEXT NOT NULL /* the text or number of an option, or other words */, relayed_question_id TEXT /* the user_questions row whose answer this passes on */);
```

## records.user_questions

```sql
CREATE TABLE user_questions(question_id TEXT NOT NULL PRIMARY KEY, question TEXT NOT NULL, options TEXT /* JSON array of 2 to 6 texts, for a choice; the user can always answer in other words */, response_type TEXT CHECK(response_type IN ('text', 'single_choice', 'multi_choice', 'secret')), purpose TEXT CHECK(purpose IN ('clarify', 'review', 'compare')), artifacts TEXT /* JSON array of up to 4 images: visual UUIDs, evidence handles or paths */, secret TEXT /* JSON object for response_type secret: name, variable, purpose, scope, agent_use_ttl_seconds */, state TEXT CHECK(state IN ('waiting', 'answered', 'withdrawn')), answer TEXT, secret_variable TEXT, created_at TEXT, answered_at TEXT);
```

## records.elapsed

```sql
CREATE TABLE elapsed(ms INTEGER NOT NULL);
```

## records.calendar

```sql
CREATE TABLE calendar(seq INTEGER NOT NULL, epoch TEXT NOT NULL, date TEXT NOT NULL, time TEXT NOT NULL, weekday TEXT NOT NULL, is_weekday INTEGER NOT NULL, at TEXT NOT NULL, zone TEXT NOT NULL);
```

## records.standing_watches

```sql
CREATE TABLE standing_watches(watch_id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, prompt TEXT NOT NULL /* what each run is asked to do */, conditions TEXT NOT NULL /* a JSON array of {"kind":"timer"} with one of every_minutes (from 15), at, delay_ms or calendar
  {days,times}, and time_zone for at and calendar; {"kind":"git_ref"} with root and ref;
  {"kind":"file_change"} with root and path or glob */, replaces TEXT, state TEXT NOT NULL /* proposed, kept, dismissed, expired or canceled for what this chat proposed; enabled, paused,
  disabled or completed for what the person keeps */, state_reason TEXT, last_outcome TEXT, created_at TEXT NOT NULL, ended_at TEXT);
```
