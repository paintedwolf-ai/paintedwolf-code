-- Workspace schema v1 for stock SQLite. Production uses durable main, graph virtual tables and a local catalog schema.
-- Also runnable with upstream sqlite3 for compatibility and fixture checks.
CREATE TABLE snapshot(schema_version INTEGER NOT NULL, snapshot_id TEXT NOT NULL PRIMARY KEY, root TEXT NOT NULL);
CREATE TABLE capabilities(lang TEXT NOT NULL, relation TEXT NOT NULL, construct TEXT NOT NULL, support TEXT NOT NULL CHECK(support IN (
-- codegen:GraphSupport:start
'supported', 'partial', 'inapplicable'
-- codegen:GraphSupport:end
)), reason TEXT, PRIMARY KEY(lang,relation,construct));
CREATE TABLE files(path TEXT NOT NULL PRIMARY KEY, lang TEXT NOT NULL, digest TEXT NOT NULL);
CREATE TABLE nodes(id TEXT NOT NULL PRIMARY KEY, kind TEXT NOT NULL, name TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, parent_id TEXT, lang TEXT NOT NULL);
CREATE TABLE definitions(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, qualified_name TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, lang TEXT NOT NULL);
CREATE TABLE refs(id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, target_id TEXT, owner_id TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, resolution TEXT NOT NULL);
CREATE TABLE imports(id TEXT NOT NULL PRIMARY KEY, path TEXT NOT NULL, line INTEGER NOT NULL, module TEXT NOT NULL, alias TEXT, target_path TEXT, resolution TEXT NOT NULL);
CREATE TABLE package_evidence(ecosystem TEXT NOT NULL, package_name TEXT NOT NULL, version TEXT NOT NULL, member TEXT NOT NULL, role TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, manifest_path TEXT NOT NULL, manifest_line INTEGER NOT NULL, source_digest TEXT NOT NULL, manifest_digest TEXT NOT NULL, PRIMARY KEY(path,start_byte,role));
CREATE TABLE calls(caller TEXT NOT NULL, callee TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL, returned INTEGER CHECK(returned IN (0,1)), site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT NOT NULL, callee_id TEXT NOT NULL, col INTEGER NOT NULL, result_use TEXT NOT NULL, lang TEXT NOT NULL);
CREATE TABLE unresolved_calls(site_id TEXT NOT NULL PRIMARY KEY, caller_id TEXT, spelling TEXT, path TEXT NOT NULL, line INTEGER NOT NULL, col INTEGER NOT NULL, reason TEXT NOT NULL, bounded INTEGER NOT NULL CHECK(bounded IN (0,1)));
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
CREATE TABLE diagnostics(reason TEXT NOT NULL, stage TEXT NOT NULL, relation TEXT NOT NULL, lang TEXT, path TEXT, line INTEGER, col INTEGER, entity_id TEXT, detail TEXT);
CREATE INDEX calls_by_target ON calls(callee,caller_id);
CREATE INDEX calls_by_id ON calls(callee_id,caller_id);
CREATE INDEX calls_by_owner ON calls(caller_id,callee_id);
CREATE INDEX by_target ON refs(target_id);
CREATE INDEX by_consumer ON edges(target_id,kind);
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

-- Host-populated catalogs. Storage ownership and authorization are enforced by the Go host.
ATTACH DATABASE ':memory:' AS catalog;
CREATE TABLE catalog.investigations(object_name TEXT NOT NULL PRIMARY KEY, object_type TEXT NOT NULL, generation INTEGER NOT NULL, observed_at TEXT, coverage TEXT NOT NULL, freshness TEXT NOT NULL);
CREATE TABLE catalog.investigation_sources(object_name TEXT NOT NULL, root_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, relation TEXT NOT NULL, coverage TEXT NOT NULL, reason TEXT, proof_digest TEXT NOT NULL, PRIMARY KEY(object_name,root_id,snapshot_id,relation));
CREATE TABLE catalog.edit_capabilities(lang TEXT NOT NULL, construct TEXT NOT NULL, operation TEXT NOT NULL, support TEXT NOT NULL, reason TEXT, PRIMARY KEY(lang,construct,operation));
CREATE TABLE catalog.edit_plans(plan_id TEXT NOT NULL, request_id TEXT NOT NULL, target_id TEXT NOT NULL, snapshot_id TEXT NOT NULL, operation TEXT NOT NULL, state TEXT NOT NULL, changed_files INTEGER NOT NULL, digest TEXT, reason TEXT, PRIMARY KEY(plan_id,target_id));
CREATE TABLE catalog.edit_hunks(plan_id TEXT NOT NULL, ordinal INTEGER NOT NULL, path TEXT NOT NULL, start_byte INTEGER NOT NULL, end_byte INTEGER NOT NULL, evidence_id TEXT, preview TEXT NOT NULL, PRIMARY KEY(plan_id,ordinal));
-- Insert-only request shapes. Standalone DDL alone does not implement host actions.
CREATE TABLE rename_requests(snapshot_id TEXT NOT NULL, definition_id TEXT NOT NULL, new_name TEXT NOT NULL, preview INTEGER NOT NULL DEFAULT 0);
CREATE TABLE retarget_requests(snapshot_id TEXT NOT NULL, site_id TEXT NOT NULL, expected_callee_id TEXT NOT NULL, replacement_id TEXT NOT NULL, preview INTEGER NOT NULL DEFAULT 0);
CREATE TABLE apply_requests(plan_id TEXT NOT NULL, digest TEXT NOT NULL);
