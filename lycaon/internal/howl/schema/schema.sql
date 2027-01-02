-- Workspace schema v1 for stock SQLite. Production uses durable main, graph virtual tables and a local catalog schema.
-- Also runnable with upstream sqlite3 for compatibility and fixture checks.
CREATE TABLE snapshot(schema_version INTEGER NOT NULL, snapshot_id TEXT NOT NULL PRIMARY KEY, root TEXT NOT NULL, generated_at TEXT, refreshing INTEGER);
CREATE TABLE capabilities(lang TEXT NOT NULL, relation TEXT NOT NULL, construct TEXT NOT NULL, support TEXT NOT NULL CHECK(support IN (
-- codegen:GraphSupport:start
'supported', 'partial', 'inapplicable'
-- codegen:GraphSupport:end
)), reason TEXT, PRIMARY KEY(lang,relation,construct));
CREATE TABLE files(path TEXT NOT NULL PRIMARY KEY, lang TEXT NOT NULL, digest TEXT NOT NULL, content TEXT);
-- lines.text drops a trailing '\r' on CRLF lines for reading and LIKE matching;
-- writable line operations must preserve each line's own ending when writing.
CREATE TABLE lines(path TEXT NOT NULL, line INTEGER NOT NULL, text TEXT NOT NULL, file_version TEXT NOT NULL, PRIMARY KEY(path,line));
CREATE TABLE nodes(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, parent_id TEXT, lang TEXT NOT NULL);
CREATE TABLE definitions(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, lang TEXT NOT NULL, body TEXT, file_version TEXT);
CREATE TABLE refs(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, target_id TEXT, enclosing_symbol_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, resolution TEXT NOT NULL);
CREATE TABLE imports(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, module TEXT NOT NULL, name TEXT NOT NULL, local_name TEXT, target_path TEXT, package_id TEXT, resolution TEXT NOT NULL);
CREATE TABLE packages(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, role TEXT NOT NULL, ecosystem TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL, local_path TEXT);
CREATE TABLE exports(package_id TEXT NOT NULL, module TEXT NOT NULL, package_name TEXT, name TEXT NOT NULL, definition_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL);
CREATE TABLE calls(caller TEXT NOT NULL, callee TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, returned INTEGER CHECK(returned IN (0,1)), site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT NOT NULL, callee_id TEXT NOT NULL, col INTEGER NOT NULL, result_use TEXT NOT NULL, lang TEXT NOT NULL);
CREATE TABLE unresolved_calls(site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT, spelling TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, reason TEXT NOT NULL, bounded INTEGER NOT NULL CHECK(bounded IN (0,1)), import_id TEXT, qualifier TEXT, member TEXT);
CREATE TABLE call_candidates(site_id TEXT NOT NULL, candidate_id TEXT NOT NULL, basis TEXT NOT NULL, PRIMARY KEY(site_id,candidate_id));
CREATE INDEX candidates_by_target ON call_candidates(candidate_id,site_id);
CREATE TABLE parameters(id TEXT NOT NULL PRIMARY KEY, function_id TEXT NOT NULL, position INTEGER NOT NULL, name TEXT);
CREATE TABLE arguments(site_id TEXT NOT NULL, position INTEGER NOT NULL, value_id TEXT NOT NULL, parameter_id TEXT, PRIMARY KEY(site_id,position));
CREATE TABLE returns(id TEXT NOT NULL PRIMARY KEY, function_id TEXT NOT NULL, value_id TEXT, position INTEGER NOT NULL, implicit INTEGER NOT NULL);
CREATE TABLE edges(source_id TEXT NOT NULL, target_id TEXT NOT NULL, kind TEXT NOT NULL, certainty TEXT NOT NULL, evidence_id TEXT NOT NULL, PRIMARY KEY(source_id,target_id,kind,evidence_id));
CREATE VIEW dependencies AS SELECT source_id AS producer_id,target_id AS consumer_id,kind,certainty,evidence_id FROM edges WHERE kind IN (
-- codegen:GraphEdgeKind.dependency:start
'value', 'argument', 'result', 'control', 'effect'
-- codegen:GraphEdgeKind.dependency:end
);
CREATE TABLE coverage(path TEXT NOT NULL, relation TEXT NOT NULL, complete INTEGER NOT NULL CHECK(complete IN (0,1)), examined INTEGER NOT NULL, omitted INTEGER, PRIMARY KEY(path,relation));
CREATE TABLE diagnostics(reason TEXT NOT NULL, stage TEXT NOT NULL, relation TEXT NOT NULL, lang TEXT, path TEXT, line INTEGER, col INTEGER, entity_id TEXT, detail TEXT, sites INTEGER NOT NULL);
CREATE INDEX calls_by_target ON calls(callee,caller_id);
CREATE INDEX calls_by_id ON calls(callee_id,caller_id);
CREATE INDEX calls_by_caller ON calls(caller_id,callee_id);
CREATE INDEX by_target ON refs(target_id);
CREATE INDEX by_consumer ON edges(target_id,kind);
CREATE INDEX packages_by_name ON packages(name,role);
CREATE INDEX exports_by_name ON exports(module,name);
CREATE INDEX nodes_by_path ON nodes(path,line,col);
CREATE INDEX definitions_by_name ON definitions(qualified_name);
CREATE TABLE comparison(base_revision TEXT NOT NULL, head_snapshot TEXT NOT NULL, scope TEXT NOT NULL, complete INTEGER NOT NULL);
CREATE TABLE changes(change_id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT, line INTEGER, before_id TEXT, after_id TEXT, old_name TEXT, old_path TEXT, old_line INTEGER, match_state TEXT NOT NULL);
CREATE INDEX changed_after ON changes(after_id);
CREATE INDEX changed_before ON changes(before_id);
CREATE TABLE base_calls(caller TEXT NOT NULL, callee TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, returned INTEGER CHECK(returned IN (0,1)), site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT NOT NULL, callee_id TEXT NOT NULL, col INTEGER NOT NULL, result_use TEXT NOT NULL, lang TEXT NOT NULL);
CREATE INDEX base_target ON base_calls(callee_id);
CREATE TABLE definition_pairs(before_id TEXT NOT NULL PRIMARY KEY, after_id TEXT UNIQUE, match_state TEXT NOT NULL);
CREATE TABLE changed_values(change_id TEXT NOT NULL, value_id TEXT NOT NULL, role TEXT NOT NULL, PRIMARY KEY(change_id,value_id,role));

-- Host-populated catalogs. Storage custody and authorization are enforced by the Go host.
ATTACH DATABASE ':memory:' AS catalog;
CREATE TABLE catalog.investigations(object_name TEXT NOT NULL PRIMARY KEY, object_type TEXT NOT NULL, generation INTEGER NOT NULL, observed_at TEXT, coverage TEXT NOT NULL, freshness TEXT NOT NULL);
CREATE TABLE catalog.investigation_sources(object_name TEXT NOT NULL, root_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, relation TEXT NOT NULL, coverage TEXT NOT NULL, reason TEXT, proof_digest TEXT NOT NULL, PRIMARY KEY(object_name,root_id,snapshot_id,relation));

-- Host records served by the record module. Each relation has one entry in the
-- platform relation catalog, tools/record-relations.yaml. Git, scan and
-- source relations live in each root database; session, coordination, review, sandbox and scan_status
-- relations live in the reserved records database, which this reference attaches
-- as records. HIDDEN columns are table-valued arguments.
CREATE TABLE git_commits(root_id TEXT NOT NULL, sha TEXT NOT NULL, author_time TEXT NOT NULL, commit_time TEXT NOT NULL, subject TEXT NOT NULL, parent_count INTEGER NOT NULL, first_parent TEXT, PRIMARY KEY(root_id,sha));
CREATE TABLE git_commit_files(root_id TEXT NOT NULL, sha TEXT NOT NULL, path TEXT NOT NULL, status TEXT NOT NULL, old_path TEXT, added INTEGER, deleted INTEGER, PRIMARY KEY(root_id,sha,path));
CREATE TABLE git_refs(root_id TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN (
-- codegen:GitRefKind:start
'head', 'branch', 'remote', 'tag'
-- codegen:GitRefKind:end
)), sha TEXT NOT NULL, is_head INTEGER NOT NULL, PRIMARY KEY(root_id,name));
CREATE TABLE git_status(root_id TEXT NOT NULL, path TEXT NOT NULL, index_status TEXT NOT NULL, worktree_status TEXT NOT NULL, has_editor_draft INTEGER NOT NULL, PRIMARY KEY(root_id,path));
CREATE TABLE observed_files(root_id TEXT NOT NULL, path TEXT NOT NULL, kind TEXT NOT NULL, size INTEGER, mode TEXT, content_sha256 TEXT, PRIMARY KEY(root_id,path));
CREATE TABLE git_worktree(branch TEXT NOT NULL, base_branch TEXT NOT NULL, ahead_of_base INTEGER NOT NULL, behind_base INTEGER NOT NULL);
CREATE TABLE scan_passes(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN (
-- codegen:ScanPassState:start
'running', 'settled'
-- codegen:ScanPassState:end
)), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
CREATE TABLE scan_runs(scan_id TEXT NOT NULL PRIMARY KEY, pass_id TEXT, scanner TEXT NOT NULL, root_id TEXT, canonical_path TEXT, state TEXT NOT NULL CHECK(state IN (
-- codegen:CodeScanStatus:start
'pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded'
-- codegen:CodeScanStatus:end
)), coverage_state TEXT CHECK(coverage_state IN (
-- codegen:ScanCoverageStatus:start
'complete', 'bounded', 'partial', 'unavailable'
-- codegen:ScanCoverageStatus:end
)), fingerprint_scheme TEXT NOT NULL, target_kind TEXT, target_paths TEXT, deleted_paths TEXT, categories TEXT, scan_scope TEXT, finding_set_id TEXT, execution_fingerprint TEXT, source_capture_quality TEXT, source_admission_mode TEXT, findings_stored INTEGER, findings_merged INTEGER, failure_code TEXT, error TEXT, head_sha TEXT, source_snapshot_id TEXT, replacement_scan_id TEXT, workflow_run_id TEXT, delegation_id TEXT, session_id TEXT, trigger TEXT, detail_pruned_at TEXT, long_running_at TEXT, created_at TEXT, started_at TEXT, completed_at TEXT);
CREATE TABLE scan_findings(fingerprint TEXT NOT NULL, scan_id TEXT NOT NULL, scanner TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN (
-- codegen:FindingKind:start
'sast', 'secret', 'sca', 'container', 'iac', 'license', 'custom'
-- codegen:FindingKind:end
)), rule_id TEXT NOT NULL, code TEXT, advisory_id TEXT, ecosystem TEXT, package_name TEXT, package_version TEXT, level TEXT NOT NULL, severity TEXT NOT NULL CHECK(severity IN (
-- codegen:FindingLevel:start
'critical', 'high', 'medium', 'low', 'info', 'unknown'
-- codegen:FindingLevel:end
)), severity_rank INTEGER NOT NULL, state TEXT NOT NULL, root_id TEXT, path TEXT, line INTEGER, start_column INTEGER, end_line INTEGER, end_column INTEGER, artifact_digest TEXT, artifact_current INTEGER CHECK(artifact_current IN (0,1)), scan_revision TEXT, dataflow TEXT, summary TEXT NOT NULL, introduced_at TEXT, introduced_scan_id TEXT, fixed_at TEXT, PRIMARY KEY(scan_id,fingerprint));
CREATE TABLE finding_requirements(scan_id TEXT NOT NULL, fingerprint TEXT NOT NULL, requirement TEXT NOT NULL, version TEXT NOT NULL, PRIMARY KEY(scan_id,fingerprint,requirement,version));
CREATE TABLE scan_groups(group_id TEXT NOT NULL PRIMARY KEY, scan_id TEXT NOT NULL, rule_id TEXT NOT NULL, kind TEXT CHECK(kind IN (
-- codegen:FindingKind:start
'sast', 'secret', 'sca', 'container', 'iac', 'license', 'custom'
-- codegen:FindingKind:end
)), scanner TEXT, level TEXT, message TEXT, state TEXT NOT NULL, finding_count INTEGER NOT NULL, location_count INTEGER NOT NULL, advisory_id TEXT, inventory_revision TEXT);
CREATE TABLE scan_coverage(scan_id TEXT NOT NULL, scanner TEXT NOT NULL, path TEXT, line INTEGER, start_column INTEGER, warning_kind TEXT NOT NULL, construct TEXT, rule_id TEXT, detail TEXT);
CREATE TABLE scan_totals(root_id TEXT NOT NULL, severity TEXT CHECK(severity IN (
-- codegen:FindingLevel:start
'critical', 'high', 'medium', 'low', 'info', 'unknown'
-- codegen:FindingLevel:end
)), state TEXT CHECK(state IN (
-- codegen:CodeScanStatus:start
'pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded'
-- codegen:CodeScanStatus:end
)), finding_count INTEGER NOT NULL, scanner TEXT, pass_phase TEXT, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, scan_id TEXT HIDDEN);
CREATE TABLE scan_totals_for_pass(root_id TEXT NOT NULL, scan_id TEXT NOT NULL, severity TEXT CHECK(severity IN (
-- codegen:FindingLevel:start
'critical', 'high', 'medium', 'low', 'info', 'unknown'
-- codegen:FindingLevel:end
)), state TEXT CHECK(state IN (
-- codegen:CodeScanStatus:start
'pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded'
-- codegen:CodeScanStatus:end
)), finding_count INTEGER NOT NULL, scanner TEXT, pass_phase TEXT, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, pass_id TEXT HIDDEN);
CREATE TABLE scan_comparison(root_id TEXT NOT NULL, change_kind TEXT NOT NULL CHECK(change_kind IN (
-- codegen:ScanComparisonChangeKind:start
'new', 'resolved', 'persisted'
-- codegen:ScanComparisonChangeKind:end
)), fingerprint TEXT NOT NULL, severity TEXT NOT NULL CHECK(severity IN (
-- codegen:FindingLevel:start
'critical', 'high', 'medium', 'low', 'info', 'unknown'
-- codegen:FindingLevel:end
)), rule_id TEXT NOT NULL, path TEXT, line INTEGER, baseline_scan_id TEXT NOT NULL, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, new_scan_id TEXT HIDDEN, old_scan_id TEXT HIDDEN);
CREATE TABLE scan_current_assessment(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN (
-- codegen:ScanPassState:start
'running', 'settled'
-- codegen:ScanPassState:end
)), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
CREATE TABLE scan_latest_attempt(pass_id TEXT NOT NULL PRIMARY KEY, started_at TEXT NOT NULL, required_roots TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN (
-- codegen:ScanPassState:start
'running', 'settled'
-- codegen:ScanPassState:end
)), complete INTEGER NOT NULL CHECK(complete IN (0,1)));
CREATE TABLE scan_accounting(root_id TEXT NOT NULL, group_id TEXT NOT NULL, status TEXT NOT NULL, selected INTEGER NOT NULL, candidate INTEGER NOT NULL, locationless INTEGER NOT NULL, mixed_locations INTEGER NOT NULL, workflow_revision TEXT, candidate_state TEXT NOT NULL CHECK(candidate_state IN (
-- codegen:CandidateVerdictState:start
'absent', 'draft', 'invalid', 'unavailable'
-- codegen:CandidateVerdictState:end
)) /* the verdict submitted and not accepted: absent when none waits for a repair, draft when candidate
  marks its groups, invalid when a defect keeps them unmarked, unavailable when the chat no longer
  holds it */, scope_complete INTEGER NOT NULL CHECK(scope_complete IN (0,1)), withheld INTEGER NOT NULL CHECK(withheld IN (0,1)), is_subtotal INTEGER NOT NULL CHECK(is_subtotal IN (0,1)), proof_digest TEXT NOT NULL, selector TEXT HIDDEN, inventory_revision TEXT HIDDEN);
CREATE TABLE source_files(root_id TEXT NOT NULL, path TEXT NOT NULL, branch TEXT, current_version_id TEXT, head_version_id TEXT, baseline_version_id TEXT, tip_state TEXT CHECK(tip_state IN (
-- codegen:SourceVersionState:start
'content', 'directory', 'link', 'absent', 'unresolved'
-- codegen:SourceVersionState:end
)), tip_sha256_12 TEXT, head_path TEXT, baseline_path TEXT, last_actor TEXT, change_count INTEGER NOT NULL, unrecorded INTEGER NOT NULL, settled INTEGER NOT NULL, PRIMARY KEY(root_id,path));
CREATE TABLE source_changes(seq INTEGER NOT NULL, epoch TEXT NOT NULL, root_id TEXT, path TEXT NOT NULL, actor TEXT NOT NULL, effect_kind TEXT NOT NULL CHECK(effect_kind IN (
-- codegen:SourceChangeOp:start
'write', 'create', 'rename', 'delete'
-- codegen:SourceChangeOp:end
)), change_class TEXT NOT NULL, detail TEXT, turn INTEGER, tool TEXT, cause TEXT, from_path TEXT, git_kind TEXT, git_from_ref TEXT, git_to_ref TEXT, git_from_commit TEXT, git_to_commit TEXT, git_detail TEXT, during_your_command INTEGER NOT NULL, version_id TEXT, parent_version_id TEXT, version_path TEXT, parent_version_path TEXT, worker_id TEXT, timestamp TEXT NOT NULL, PRIMARY KEY(epoch,seq));
CREATE TABLE source_lines(root_id TEXT NOT NULL, path TEXT NOT NULL, start_line INTEGER NOT NULL, end_line INTEGER NOT NULL, actor TEXT NOT NULL, detail TEXT, turn INTEGER, at TEXT, PRIMARY KEY(root_id,path,start_line));
CREATE TABLE source_diff(hunk INTEGER NOT NULL, old_line INTEGER, new_line INTEGER, op TEXT NOT NULL, actor TEXT, text TEXT NOT NULL, path TEXT HIDDEN, base_version_id TEXT HIDDEN, head_version_id TEXT HIDDEN);
ATTACH DATABASE ':memory:' AS records;
CREATE TABLE records.messages(message_id TEXT NOT NULL PRIMARY KEY, ord INTEGER NOT NULL, role TEXT NOT NULL CHECK(role IN (
-- codegen:MessageRole:start
'user', 'assistant', 'tool', 'system'
-- codegen:MessageRole:end
)), kind TEXT CHECK(kind IN (
-- codegen:MessageKind:start
'workflow_boundary', 'progress_complete', 'progress_update', 'workflow_feedback', 'workflow_explain', 'draft', 'index_warming', 'superseded', 'blueprint', 'agent_note', 'completion_report', 'iteration_cap_closeout', 'host_kick', 'coordinator_guidance', 'host_nudge', 'standing_watch_prompt', 'host_loop_wake', 'host_secret_redaction_notice', 'user_continuation', 'worker_assignment', 'worker_card', 'worker_continuation', 'worker_decision_answer', 'person_decision', 'closeout_blocked', 'prompt_not_restored'
-- codegen:MessageKind:end
)), worker_id TEXT, created_at TEXT NOT NULL, source_seq INTEGER NOT NULL, body TEXT NOT NULL);
CREATE TABLE records.message_parts(message_id TEXT NOT NULL, part_ord INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN (
-- codegen:MessagePartKind:start
'text', 'tool_result', 'handle', 'content', 'tool_call'
-- codegen:MessagePartKind:end
)), tool TEXT, tool_call_id TEXT, handle_id TEXT, arguments TEXT, body TEXT, source_seq INTEGER NOT NULL, PRIMARY KEY(message_id,part_ord));
CREATE TABLE records.observations(handle_id TEXT NOT NULL, session_id TEXT NOT NULL, message_id TEXT, worker_id TEXT, agent_type TEXT, leg_id TEXT, run_id TEXT, tool TEXT NOT NULL, kind TEXT NOT NULL, shape TEXT, root_id TEXT, path TEXT, line INTEGER, end_line INTEGER, url TEXT, status TEXT NOT NULL, exit_code INTEGER, rejection_code TEXT, untrusted INTEGER NOT NULL, trust TEXT, verified INTEGER NOT NULL, resolution TEXT NOT NULL, line_count INTEGER NOT NULL, complete INTEGER NOT NULL, snippet TEXT, created_at TEXT NOT NULL, scope TEXT HIDDEN, PRIMARY KEY(session_id,handle_id));
CREATE TABLE records.observation_lines(handle_id TEXT NOT NULL, session_id TEXT NOT NULL /* each session numbers its own handles; the lines of this one come first */, line_no INTEGER NOT NULL /* skips the lines a result left out */, stream TEXT /* stdout or stderr; the lines of stderr follow those of stdout */, text TEXT NOT NULL, scope TEXT HIDDEN, PRIMARY KEY(session_id,handle_id,line_no));
CREATE TABLE records.search(rank INTEGER NOT NULL PRIMARY KEY /* 1 is the best match */, kind TEXT NOT NULL, handle_id TEXT, message_id TEXT, session_id TEXT NOT NULL, worker_id TEXT, tool TEXT, path TEXT, url TEXT, snippet TEXT, created_at TEXT, query TEXT HIDDEN /* words that must all occur, a "phrase" in double quotes, OR and NOT in capitals */, scope TEXT HIDDEN /* this chat and its workers; a coordinator can say 'project' or 'all' */);
CREATE TABLE records.process_details(id TEXT NOT NULL PRIMARY KEY, incarnation TEXT NOT NULL /* the run of the app that started it */, mode TEXT NOT NULL, command TEXT NOT NULL, exit_code INTEGER, signal TEXT, refusals INTEGER /* refusals, without those by the Linux kernel itself, such as refused reads; NULL when not all were counted */, reason TEXT /* why it ended; end_unknown means its end was not recorded */, failure TEXT, started_at TEXT NOT NULL, ended_at TEXT /* NULL while it runs, and when reason is end_unknown */, quiet_ms INTEGER /* milliseconds since the program last wrote output, counted on after its end; compare with >= to wait for quiet */);
CREATE TABLE records.output(seq INTEGER NOT NULL /* order across tasks within one epoch; read on with this epoch and seq > the last one seen, from seq > 0 */, epoch TEXT NOT NULL /* one run of the app; seq starts again in the next */, task_id TEXT NOT NULL, "offset" INTEGER NOT NULL /* first byte in the task's whole output */, end_offset INTEGER NOT NULL /* the byte after the last */, text TEXT NOT NULL, PRIMARY KEY(task_id,epoch,"offset"));
CREATE TABLE records.network(task_id TEXT NOT NULL, host TEXT NOT NULL, port INTEGER NOT NULL, transport TEXT NOT NULL, request_method TEXT NOT NULL, request_path TEXT NOT NULL, response_status INTEGER, outcome TEXT, allowed INTEGER NOT NULL /* 1 when policy allowed the dial; says nothing about the reply */, inherited INTEGER NOT NULL, attempts INTEGER NOT NULL, dial_error TEXT, rule_pack TEXT, rule_id TEXT, rule_title TEXT, PRIMARY KEY(task_id,host,port,transport,request_method,request_path,allowed,inherited));
CREATE TABLE records.confinement(task_id TEXT NOT NULL PRIMARY KEY, confined INTEGER NOT NULL, host_execution INTEGER NOT NULL, network_mode TEXT, network_posture TEXT, boundary_refusal TEXT /* 'subject' when a refused destination in network explains the failure; NULL does not rule out a refused file */, socks_proxy INTEGER NOT NULL /* 1 when the program's environment names the app's proxy */, process_control INTEGER NOT NULL, credential_store INTEGER NOT NULL, local_listen INTEGER NOT NULL, local_listen_ports TEXT, loopback_connect INTEGER NOT NULL, loopback_connect_ports TEXT, remote_package_environment TEXT, remote_package_hosts TEXT, remote_package_read_paths TEXT, settled_processes INTEGER NOT NULL, sandbox_refusals_omitted INTEGER /* NULL when not all were counted */, refusal_witness TEXT /* incomplete or unavailable when sandbox_refusals may lack some; always incomplete on Linux */);
CREATE TABLE records.sandbox_refusals(task_id TEXT NOT NULL, operation TEXT NOT NULL, target TEXT NOT NULL /* refusals by the Linux kernel itself, such as refused reads, are not listed */, process TEXT NOT NULL, count INTEGER NOT NULL, recovery TEXT NOT NULL, "grant" TEXT, layer TEXT, peer_refusal TEXT NOT NULL, own_socket_reference TEXT, PRIMARY KEY(task_id,operation,target,process,peer_refusal));
CREATE TABLE records.workers(worker_id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, agent_type TEXT, role TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN (
-- codegen:WorkerState:start
'planned', 'waiting', 'working', 'asking', 'delivered', 'idle', 'failed', 'recovering', 'closed'
-- codegen:WorkerState:end
)), reason TEXT, workspace_state TEXT CHECK(workspace_state IN (
-- codegen:WorkerRosterWorkspaceState:start
'shared', 'retained', 'preparing', 'refreshed', 'reset', 'recovering', 'unreadable'
-- codegen:WorkerRosterWorkspaceState:end
)), about TEXT, parked_reason TEXT, parked_until TEXT, latest_task_id TEXT, child_session_id TEXT, blueprint_path TEXT, unread_messages INTEGER NOT NULL, replies_waiting INTEGER NOT NULL, results_ahead INTEGER NOT NULL, brief TEXT, scope TEXT, files TEXT, after_workers TEXT, review_of TEXT, shared_context TEXT, workflow_work_id TEXT, stop TEXT, stop_reason TEXT, outcome TEXT, round INTEGER, attention_rank INTEGER, started_at TEXT, updated_at TEXT, ended_at TEXT);
CREATE TABLE records.worker_rounds(worker_id TEXT NOT NULL, round INTEGER, seq INTEGER, agent_type TEXT, scope_mode TEXT CHECK(scope_mode IN (
-- codegen:TaskScopeMode:start
'read', 'write'
-- codegen:TaskScopeMode:end
)), from_actor TEXT, text TEXT, settled INTEGER, changed INTEGER, overlay_id TEXT, needs_reply INTEGER NOT NULL, reply_to TEXT /* JSON array of answered seq, NULL for none; answers 4: EXISTS (SELECT 1 FROM json_each(reply_to) WHERE value=4) */, reply_state TEXT CHECK(reply_state IN (
-- codegen:WorkerReplyState:start
'waiting', 'answered', 'ended'
-- codegen:WorkerReplyState:end
)), unread INTEGER, read_at TEXT, read_state TEXT CHECK(read_state IN (
-- codegen:WorkerMessageReadState:start
'read', 'unread', 'blocked'
-- codegen:WorkerMessageReadState:end
)), opened_round INTEGER, started_by TEXT CHECK(started_by IN (
-- codegen:WorkerRoundStartedBy:start
'dispatch', 'instruction', 'continuation'
-- codegen:WorkerRoundStartedBy:end
)), next_round INTEGER, next_refused TEXT CHECK(next_refused IN (
-- codegen:WorkerRoundNextRefused:start
'spend_limit', 'workflow_stopped', 'approval_withdrawn', 'results_waiting', 'result_unsealed', 'write_overlap', 'coordination_profile_required', 'instructions_unreadable'
-- codegen:WorkerRoundNextRefused:end
)), result_handle TEXT, decide_with TEXT /* JSON array of the relations that still take this result: landings, rejections, shelvings */, created_at TEXT NOT NULL, PRIMARY KEY(worker_id,round,seq));
CREATE TABLE records.notes(note_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, seq INTEGER, round INTEGER, text TEXT NOT NULL, needs_reply INTEGER NOT NULL CHECK(needs_reply IN (0,1)), reply_to TEXT /* JSON array of the numbers it answers */, created_at TEXT);
CREATE TABLE records.instructions(instruction_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, text TEXT NOT NULL, goal TEXT /* a new standing goal, only when the goal changes */, agent_type TEXT /* another agent for the next round */, seq INTEGER, outcome TEXT CHECK(outcome IN (
-- codegen:WorkerInstructOutcome:start
'queued', 'started'
-- codegen:WorkerInstructOutcome:end
)), round INTEGER, job_id TEXT, created_at TEXT);
CREATE TABLE records.worker_reports(task_id TEXT NOT NULL PRIMARY KEY, leg_status TEXT NOT NULL, declared_leg_status TEXT CHECK(declared_leg_status IN (
-- codegen:CompletionLegStatus:start
'complete', 'partial', 'blocked'
-- codegen:CompletionLegStatus:end
)), report_evaluated INTEGER NOT NULL, hint_code TEXT, brief TEXT, suggested_next_task TEXT, objectives_met TEXT, remaining_risk TEXT, findings TEXT, finding_dispositions TEXT, coverage_gaps TEXT, coverage_review TEXT, cited_urls TEXT, cited_results TEXT, evidence_obligations TEXT, verification TEXT, grounding TEXT, policy_feedback TEXT, workspace_dirty INTEGER, survey_tools TEXT, receipt_count INTEGER, failure TEXT, error TEXT);
CREATE TABLE records.deliveries(task_id TEXT NOT NULL PRIMARY KEY, leg_status TEXT NOT NULL, summary TEXT NOT NULL /* the result itself; the coordinator receives this row, not the text of your replies */, findings TEXT, coverage_gaps TEXT, coverage_review TEXT, verification TEXT, cited_urls TEXT, cited_results TEXT, objectives_met TEXT, remaining_risk TEXT, suggested_next_task TEXT, delivered_at TEXT NOT NULL);
CREATE TABLE records.worker_paths(task_id TEXT NOT NULL, root_id TEXT, path TEXT NOT NULL /* Parent folders created along the way are not listed separately. */, kind TEXT NOT NULL CHECK(kind IN (
-- codegen:WorkerPathKind:start
'scope', 'file', 'read', 'touched', 'reported'
-- codegen:WorkerPathKind:end
)), PRIMARY KEY(task_id,root_id,path,kind));
CREATE TABLE records.path_reservations(path TEXT NOT NULL, root_id TEXT, task_id TEXT NOT NULL, leg_label TEXT, PRIMARY KEY(path,task_id));
CREATE TABLE records.overlay_paths(overlay_id TEXT NOT NULL, worker_id TEXT NOT NULL, root_id TEXT NOT NULL, path TEXT NOT NULL, change_kind TEXT NOT NULL, complete INTEGER NOT NULL, PRIMARY KEY(overlay_id,root_id,path));
CREATE TABLE records.result_changes(overlay_id TEXT NOT NULL, path TEXT NOT NULL, status TEXT NOT NULL /* what landing would do with the path now; clean lands as it is */, reason TEXT, hunk_count INTEGER, conflict_tier TEXT, overlapping_results TEXT /* JSON array of the results that change it too */, worker_delta TEXT /* the lines that the worker changed; NULL where there is no text to compare */, project_delta TEXT /* in a conflict, the lines that the project changed meanwhile */, base TEXT, project TEXT, worker TEXT /* the three texts of a conflict */, resolution TEXT /* JSON, an element that landings.resolutions takes */, PRIMARY KEY(overlay_id,path));
CREATE TABLE records.landings(landing_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, resolutions TEXT, dropped_paths TEXT, outcome TEXT NOT NULL /* requested until the command ends, then landed, conflicts, refused or interrupted */, code TEXT, conflicting_paths TEXT /* JSON array; result_changes holds each conflict */, report TEXT /* JSON, what the landing did path by path */, requested_at TEXT NOT NULL, settled_at TEXT);
CREATE TABLE records.rejections(rejection_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, reason TEXT, outcome TEXT NOT NULL /* requested until the command ends, then rejected, refused or interrupted */, code TEXT, report TEXT /* JSON, with the results built on this one that went with it */, requested_at TEXT NOT NULL, settled_at TEXT);
CREATE TABLE records.shelvings(shelving_id TEXT NOT NULL PRIMARY KEY, overlay_id TEXT NOT NULL, reason TEXT NOT NULL, outcome TEXT NOT NULL /* requested until the command ends, then shelved, refused or interrupted */, code TEXT, report TEXT /* JSON */, requested_at TEXT NOT NULL, settled_at TEXT);
CREATE TABLE records.shared_findings(finding_id TEXT NOT NULL PRIMARY KEY, seq INTEGER NOT NULL, agent TEXT, summary TEXT NOT NULL, body TEXT, ref TEXT NOT NULL, created_at TEXT NOT NULL);
CREATE TABLE records.review_runs(run_id TEXT NOT NULL PRIMARY KEY, phase TEXT NOT NULL, revision TEXT, work_ids TEXT, questions TEXT, review_prerequisite TEXT);
CREATE TABLE records.review_assignments(assignment_id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, work_id TEXT, agent TEXT, purpose TEXT, job_status TEXT, revision TEXT, predecessor_job_ids TEXT);
CREATE TABLE records.review_subjects(assignment_id TEXT NOT NULL PRIMARY KEY, purpose TEXT, coverage_required INTEGER, revision TEXT, facts TEXT, candidate TEXT, subject TEXT NOT NULL);
CREATE TABLE records.scan_status(pass_id TEXT NOT NULL, started_at TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN (
-- codegen:ScanPassState:start
'running', 'settled'
-- codegen:ScanPassState:end
)), complete INTEGER NOT NULL CHECK(complete IN (0,1)), current_assessment INTEGER NOT NULL CHECK(current_assessment IN (0,1)), latest_attempt INTEGER NOT NULL CHECK(latest_attempt IN (0,1)), severity TEXT NOT NULL CHECK(severity IN (
-- codegen:FindingLevel:start
'critical', 'high', 'medium', 'low', 'info', 'unknown'
-- codegen:FindingLevel:end
)), open_count INTEGER, PRIMARY KEY(pass_id,severity));
CREATE TABLE records.host_resources(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN (
-- codegen:HostResourceStatus:start
'available', 'unavailable', 'unknown'
-- codegen:HostResourceStatus:end
)), host_support TEXT NOT NULL, connection_mode TEXT NOT NULL, access_policy TEXT NOT NULL, required_grant TEXT);
CREATE TABLE records.sandbox_roots(path TEXT NOT NULL /* what the sandbox was opened for; other paths may be readable too */, access TEXT NOT NULL, source TEXT NOT NULL, PRIMARY KEY(path,access));
CREATE TABLE records.grants(name TEXT NOT NULL PRIMARY KEY, state TEXT NOT NULL CHECK(state IN (
-- codegen:CapabilityGrantState:start
'granted', 'requestable', 'denied', 'unsupported'
-- codegen:CapabilityGrantState:end
)) /* for a command; a rule may still refuse the target of a requestable one */, scope TEXT, ask_required INTEGER /* NULL when it depends on the target */);
CREATE TABLE records.processes(pid INTEGER NOT NULL /* only what this session started, unless the call requests process_control */, incarnation TEXT NOT NULL /* tells this process from others that had its pid */, ppid INTEGER NOT NULL, name TEXT NOT NULL, state TEXT, owned INTEGER /* NULL when the host hides what started it */, job_id TEXT, started_at TEXT, cpu_ms INTEGER, resident_bytes INTEGER, captured_at TEXT NOT NULL, PRIMARY KEY(pid,incarnation));
CREATE TABLE records.listening_ports(port INTEGER NOT NULL /* only this session's, unless the call requests process_control; no row does not mean it is free */, protocol TEXT NOT NULL, address TEXT NOT NULL, pid INTEGER, incarnation TEXT, owned INTEGER, job_id TEXT, captured_at TEXT NOT NULL, PRIMARY KEY(port,protocol,address,pid));
CREATE TABLE records.system_info(os TEXT NOT NULL, arch TEXT, os_version TEXT, cpu_count INTEGER, memory_bytes INTEGER);
CREATE TABLE records.command_results(rerun_key TEXT NOT NULL PRIMARY KEY, command TEXT NOT NULL, exit_status INTEGER, stdout_digest TEXT, stderr_digest TEXT, run_outcome TEXT, runs INTEGER NOT NULL, observed_at TEXT);
CREATE TABLE records.endpoint_readiness(target TEXT NOT NULL /* an http or https URL, or HOST:PORT on this machine; it is asked only while a wait or subscribe names it with = */, protocol TEXT NOT NULL /* http or tcp */, method TEXT NOT NULL /* GET or HEAD, GET unless the query names one; empty for tcp */, probe_generation TEXT NOT NULL, ready INTEGER NOT NULL /* 1 when a connection was accepted, and for http when status is 200 to 399 */, status INTEGER, observed_at TEXT, PRIMARY KEY(target,protocol,method,probe_generation));
CREATE TABLE records.coverage(relation TEXT NOT NULL, reason TEXT NOT NULL, subject TEXT, count INTEGER NOT NULL /* how much is missing; 1 when the number is not known */);
CREATE TABLE records.costs(part TEXT NOT NULL PRIMARY KEY, estimated_nano_usd INTEGER NOT NULL, prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, cache_savings_nano_usd INTEGER, cache_unpriced_tokens INTEGER, task_count INTEGER, estimate_coverage TEXT, unpriced_tokens INTEGER, unknown_calls INTEGER, unknown_charged_calls INTEGER, host_measured_tokens INTEGER);
CREATE TABLE records.cost_pricing(source TEXT NOT NULL PRIMARY KEY, priced_at TEXT);
CREATE TABLE records.workflows(id TEXT NOT NULL, source TEXT NOT NULL, version TEXT, name TEXT, summary TEXT, trigger TEXT, topology TEXT, initial_posture TEXT, requires_agent INTEGER, requires_repo INTEGER, supports_blueprints INTEGER, report_enabled INTEGER, phases TEXT, presets TEXT, request TEXT, parameters TEXT, PRIMARY KEY(source,id));
CREATE TABLE records.workflow_run_details(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, current_phase TEXT, parent_run_id TEXT, revision INTEGER NOT NULL, pause_reason TEXT, attach_policy TEXT, blueprint_path TEXT, start_message_id TEXT, end_message_id TEXT, failure_code TEXT, failure_phase TEXT, failure_stage TEXT, failure_retryable INTEGER, failure_message TEXT);
CREATE TABLE records.workflow_phases(run_id TEXT NOT NULL, phase_id TEXT NOT NULL, ordinal INTEGER NOT NULL, is_current INTEGER NOT NULL, terminal INTEGER NOT NULL, next_phase TEXT, human_approval INTEGER NOT NULL, advances_automatically INTEGER NOT NULL, PRIMARY KEY(run_id,phase_id));
CREATE TABLE records.fanout_legs(id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, phase_id TEXT NOT NULL, workflow_work_id TEXT NOT NULL, agent_type TEXT NOT NULL, subject TEXT NOT NULL, prompt TEXT NOT NULL, done_when TEXT, scope TEXT, rationale TEXT, threat_model TEXT);
CREATE TABLE records.phase_exits(id TEXT NOT NULL PRIMARY KEY, transition_id TEXT);
CREATE TABLE records.verdicts(id TEXT NOT NULL PRIMARY KEY, run_id TEXT NOT NULL, phase_id TEXT NOT NULL, verdict TEXT NOT NULL, cited_evidence TEXT, cited_urls TEXT, outcome TEXT, attempt INTEGER);
CREATE TABLE records.workflow_compositions(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, name TEXT, manifest TEXT, template_id TEXT, params TEXT, check_only INTEGER, effective_summary TEXT);
CREATE TABLE records.workflow_saves(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL, trigger_label TEXT);
CREATE TABLE records.workflow_proposals(id TEXT NOT NULL PRIMARY KEY, workflow_id TEXT NOT NULL, workflow_version TEXT NOT NULL);
CREATE TABLE records.blueprint_plans(id TEXT NOT NULL PRIMARY KEY, blueprint_path TEXT NOT NULL);
CREATE TABLE records.secrets(reference TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, variable TEXT, purpose TEXT, scope TEXT NOT NULL CHECK(scope IN (
-- codegen:ManagedSecretScope:start
'chat', 'project'
-- codegen:ManagedSecretScope:end
)), chat_title TEXT, chat_deleted INTEGER NOT NULL, origin TEXT NOT NULL CHECK(origin IN (
-- codegen:ManagedSecretOrigin:start
'generated', 'ask_user_response', 'detected', 'file_marked', 'composer_marked', 'settings_entered', 'cookie_jar', 'token_jar'
-- codegen:ManagedSecretOrigin:end
)), custody TEXT, format TEXT CHECK(format IN (
-- codegen:ManagedSecretFormat:start
'base64url', 'hex', 'alphanumeric'
-- codegen:ManagedSecretFormat:end
)), entropy_bits INTEGER, state TEXT NOT NULL, version INTEGER NOT NULL, created_at TEXT NOT NULL, agent_use_ends_at TEXT, value_replaced_at TEXT, last_used_at TEXT, use_count INTEGER NOT NULL, last_revealed_at TEXT, reveal_count INTEGER NOT NULL);
CREATE TABLE records.tasks(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, state TEXT NOT NULL, sub_state TEXT, outcome TEXT, result_ref TEXT, accounted INTEGER, carries_on INTEGER, started_seq INTEGER, settled_seq INTEGER, running_ms INTEGER);
CREATE TABLE records.events(seq INTEGER NOT NULL, epoch TEXT NOT NULL, kind TEXT NOT NULL, task_id TEXT, requirement_id TEXT, task_outcome TEXT, requirement_state TEXT, PRIMARY KEY(epoch,seq));
CREATE TABLE records.requirements(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, parent_id TEXT, subject TEXT, state TEXT NOT NULL, reason TEXT, same_content INTEGER);
CREATE TABLE records.plan(id INTEGER NOT NULL PRIMARY KEY, label TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN (
-- codegen:ProgressItemState:start
'pending', 'done', 'na', 'optional'
-- codegen:ProgressItemState:end
)), position INTEGER);
CREATE TABLE records.plan_checks(id INTEGER NOT NULL PRIMARY KEY, plan_id INTEGER NOT NULL, kind TEXT NOT NULL CHECK(kind IN (
-- codegen:VerificationPredicateKind:start
'page_count', 'transition', 'suite', 'exit_status'
-- codegen:VerificationPredicateKind:end
)), artifact_kind TEXT NOT NULL CHECK(artifact_kind IN (
-- codegen:VerificationArtifactKind:start
'file', 'source_tree', 'deployment'
-- codegen:VerificationArtifactKind:end
)), artifact_identity TEXT NOT NULL, artifact_version TEXT NOT NULL, selector TEXT, checker TEXT, action_selector TEXT, expected TEXT, minimum INTEGER, maximum INTEGER, superseded_by INTEGER, decision TEXT NOT NULL DEFAULT 'unverified' CHECK(decision IN (
-- codegen:VerificationDecision:start
'verified', 'failed', 'unverified', 'skipped'
-- codegen:VerificationDecision:end
)), reason TEXT, receipt_id TEXT, same_content INTEGER);
CREATE TABLE records.result_acknowledgements(result_ref TEXT NOT NULL PRIMARY KEY);
CREATE TABLE records.worker_details(id TEXT NOT NULL PRIMARY KEY, worker_id TEXT NOT NULL, worker TEXT NOT NULL, round INTEGER, brief TEXT, review_of TEXT, root_id TEXT, workflow_run_id TEXT, workflow_phase TEXT, workflow_work_id TEXT, spawn_reason TEXT, execution_target TEXT CHECK(execution_target IN (
-- codegen:ExecutionTarget:start
'local', 'runner'
-- codegen:ExecutionTarget:end
)), disposition TEXT, shelve_reason TEXT, turns INTEGER, tool_calls INTEGER, started_at TEXT, completed_at TEXT);
CREATE TABLE records.scan_details(id TEXT NOT NULL PRIMARY KEY, categories TEXT, finding_count INTEGER);
CREATE TABLE records.scan_requests(request_id TEXT NOT NULL PRIMARY KEY, categories TEXT /* JSON array of categories; every category when left out */, paths TEXT /* JSON array of files and folders; left out, a coordinator scans its whole folder as one pass and a
  worker its own copy */, state TEXT CHECK(state IN (
-- codegen:ScanRequestState:start
'requested', 'started', 'settled', 'failed'
-- codegen:ScanRequestState:end
)) /* settled once every scan that it started has ended, in whatever way; failed when not all of it started */, pass_id TEXT /* the pass of a whole folder */, scan_ids TEXT /* JSON array of scan_runs.scan_id; the scanners of a pass join as they start */, selection_fault TEXT /* why the last known scanners ran: the selection of the project could not be read */, error TEXT /* why not all of it started */, created_at TEXT);
CREATE TABLE records.verification_details(id TEXT NOT NULL PRIMARY KEY, check_id INTEGER NOT NULL, tool_call_id TEXT, disposition TEXT, exit_status INTEGER, receipt_id TEXT, method TEXT, executed INTEGER, observed TEXT, count INTEGER, decision TEXT, reason TEXT, refusal_code TEXT, note TEXT, same_content INTEGER);
CREATE TABLE records.decision_requests(request_id TEXT NOT NULL PRIMARY KEY, worker_id TEXT, worker TEXT, round INTEGER, question TEXT NOT NULL, options TEXT /* JSON array of two or more texts; NULL asks an open question */, blocker_class TEXT CHECK(blocker_class IN (
-- codegen:WorkerBlockerClass:start
'decision', 'checkpoint', 'sandbox'
-- codegen:WorkerBlockerClass:end
)) /* who must decide: checkpoint is for the user, sandbox is a boundary of this host; decision when left out */, artifacts TEXT /* JSON array of up to 4 image UUIDs; two or more are choices */, retry_of TEXT, state TEXT CHECK(state IN (
-- codegen:RecordQuestionState:start
'waiting', 'answered', 'withdrawn'
-- codegen:RecordQuestionState:end
)), created_at TEXT, answered_at TEXT);
CREATE TABLE records.decision_answers(request_id TEXT NOT NULL PRIMARY KEY, answer TEXT NOT NULL /* the text or number of an option, or other words */, relayed_question_id TEXT /* the user_questions row whose answer this passes on */);
CREATE TABLE records.user_questions(question_id TEXT NOT NULL PRIMARY KEY, question TEXT NOT NULL, options TEXT /* JSON array of 2 to 6 texts, for a choice; the user can always answer in other words */, response_type TEXT CHECK(response_type IN (
-- codegen:FeedbackResponseType:start
'text', 'single_choice', 'multi_choice', 'secret'
-- codegen:FeedbackResponseType:end
)), purpose TEXT CHECK(purpose IN (
-- codegen:AskPurpose:start
'clarify', 'review', 'compare'
-- codegen:AskPurpose:end
)), artifacts TEXT /* JSON array of up to 4 images: visual UUIDs, evidence handles or paths */, secret TEXT /* JSON object for response_type secret: name, variable, purpose, scope, agent_use_ttl_seconds */, state TEXT CHECK(state IN (
-- codegen:RecordQuestionState:start
'waiting', 'answered', 'withdrawn'
-- codegen:RecordQuestionState:end
)), answer TEXT, secret_variable TEXT, created_at TEXT, answered_at TEXT);
CREATE TABLE records.elapsed(ms INTEGER NOT NULL);
CREATE TABLE records.calendar(seq INTEGER NOT NULL, epoch TEXT NOT NULL, date TEXT NOT NULL, time TEXT NOT NULL, weekday TEXT NOT NULL, is_weekday INTEGER NOT NULL, at TEXT NOT NULL, zone TEXT NOT NULL);
CREATE TABLE records.standing_watches(watch_id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, prompt TEXT NOT NULL /* what each run is asked to do */, conditions TEXT NOT NULL /* a JSON array of {"kind":"timer"} with one of every_minutes (from 15), at, delay_ms or calendar
  {days,times}, and time_zone for at and calendar; {"kind":"git_ref"} with root and ref;
  {"kind":"file_change"} with root and path or glob */, replaces TEXT, state TEXT NOT NULL /* proposed, kept, dismissed, expired or canceled for what this chat proposed; enabled, paused,
  disabled or completed for what the person keeps */, state_reason TEXT, last_outcome TEXT, created_at TEXT NOT NULL, ended_at TEXT);
