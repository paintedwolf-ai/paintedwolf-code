package invocation

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// validateProgramStart bounds receipt metadata by the catalog trace ceilings.
func validateProgramStart(s toolcontract.ProgramStart) error {
	if err := s.Version.Validate(); err != nil {
		return err
	}
	limits, err := receiptLimits()
	if err != nil {
		return err
	}
	if int64(len(s.Nodes)) > limits.nodes || int64(1+len(s.Sources)+len(s.Nodes))+limits.parentEvents > limits.events {
		return fmt.Errorf("program receipt metadata exceeds catalog count ceiling")
	}
	bytes := int64(len(s.PlanReference) + len(s.Version.SourceReference))
	for _, source := range s.Sources {
		bytes += 512 + int64(len(source.UnitID)+len(source.Pin.SourceID)+len(source.Pin.Revision)+len(source.DetailReference))
		if bytes+limits.parentBytes > limits.bytes {
			return fmt.Errorf("program source metadata exceeds trace byte ceiling")
		}
	}
	for _, node := range s.Nodes {
		bytes += 128 + int64(len(node.ID)+len(node.SourceUnitID))
		if bytes+limits.parentBytes > limits.bytes {
			return fmt.Errorf("program node metadata exceeds trace byte ceiling")
		}
	}

	if len(s.Sources) == 0 || (s.SyntaxValidated && s.PlanReference == "") || (!s.SyntaxValidated && (s.PlanReference != "" || len(s.Nodes) != 0)) {
		return fmt.Errorf("program requires retained plan, source and static nodes")
	}
	sources := make(map[string]toolcontract.SourcePin, len(s.Sources))
	for _, source := range s.Sources {
		pin := source.Pin
		if source.UnitID == "" || source.DetailReference == "" || pin.SourceID == "" || pin.Revision == "" || !validDigest(pin.SHA256) || pin.StartByte < 0 || pin.EndByte < pin.StartByte {
			return fmt.Errorf("invalid program source identity")
		}
		if pin.Representation != toolcontract.UTF8SourceBytes {
			return fmt.Errorf("program source requires exact UTF-8 syntax bytes")
		}
		if _, ok := sources[source.UnitID]; ok {
			return fmt.Errorf("duplicate program source")
		}
		sources[source.UnitID] = pin
	}
	root, ok := sources[s.Version.SourceUnitID]
	if !ok || root.SHA256 != s.Version.SourceDigest {
		return fmt.Errorf("root source identity differs from submitted program")
	}
	nodes := make(map[string]bool, len(s.Nodes))
	for _, node := range s.Nodes {
		source, ok := sources[node.SourceUnitID]
		if !ok || node.ID == "" || nodes[node.ID] || node.Span.Line < 1 || node.Span.Column < 1 || int64(node.Span.StartByte) < source.StartByte || node.Span.EndByte < node.Span.StartByte || int64(node.Span.EndByte) > source.EndByte {
			return fmt.Errorf("invalid or duplicate static program node")
		}
		nodes[node.ID] = true
	}
	return nil
}

// BeginProgram attaches to the real running model receipt in one writer transaction.
// It neither opens another model call nor settles the outer invocation.
func (r *SQLRecorder) BeginProgram(ctx context.Context, in toolcontract.ProgramStart) error {
	if err := validateProgramStart(in); err != nil {
		return err
	}
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertProgram(ctx, tx, in); err != nil {
		return err
	}
	return tx.Commit()
}

func programTraceFootprint(s toolcontract.ProgramStart) (int64, int64) {
	bytes := int64(len(s.PlanReference) + len(s.Version.SourceReference))
	for _, source := range s.Sources {
		bytes += 512 + int64(len(source.UnitID)+len(source.Pin.SourceID)+len(source.Pin.Revision)+len(source.DetailReference))
	}
	for _, node := range s.Nodes {
		bytes += 128 + int64(len(node.ID)+len(node.SourceUnitID))
	}
	return int64(1 + len(s.Sources) + len(s.Nodes)), bytes
}

func insertProgram(ctx context.Context, tx *sql.Tx, in toolcontract.ProgramStart) error {
	var state api.InvocationStatus
	if err := tx.QueryRowContext(ctx, "SELECT status FROM invocation_receipts WHERE id = ?", in.Version.ParentReceiptID).Scan(&state); err != nil {
		return fmt.Errorf("program parent: %w", err)
	}
	if state != api.InvocationStatusRunning {
		return fmt.Errorf("program parent is not running")
	}
	if _, err := db.New(tx).MarkInvocationReceiptStarted(ctx, in.Version.ParentReceiptID); err != nil {
		return fmt.Errorf("mark program parent started: %w", err)
	}
	events, bytes := programTraceFootprint(in)
	v := in.Version
	_, err := tx.ExecContext(ctx, `INSERT INTO invocation_programs (id,parent_receipt_id,root_execution_id,language_version,catalog_digest,source_unit_id,source_digest,source_ref,source_exact,plan_ref,syntax_validated,state,trace_events,trace_bytes,started_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,'running',?,?,?)`, v.ProgramID, v.ParentReceiptID, v.RootExecutionID, v.LanguageVersion, v.CatalogDigest, v.SourceUnitID, v.SourceDigest, v.SourceReference, in.SourceExact, in.PlanReference, in.SyntaxValidated, events, bytes, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("begin program: %w", err)
	}
	for _, source := range in.Sources {
		pin := source.Pin
		_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_sources (program_id,source_unit_id,source_id,revision,representation,sha256,start_byte,end_byte,detail_ref) VALUES (?,?,?,?,?,?,?,?,?)`, v.ProgramID, source.UnitID, pin.SourceID, pin.Revision, pin.Representation, pin.SHA256, pin.StartByte, pin.EndByte, source.DetailReference)
		if err != nil {
			return err
		}
	}
	for _, node := range in.Nodes {
		_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_nodes (program_id,node_id,source_unit_id,start_byte,end_byte,line,column_number) VALUES (?,?,?,?,?,?,?)`, v.ProgramID, node.ID, node.SourceUnitID, node.Span.StartByte, node.Span.EndByte, node.Span.Line, node.Span.Column)
		if err != nil {
			return err
		}
	}
	return nil
}

// RegisterSourceUnit records a reached sourced unit and its static nodes on a
// running program before any statement in that unit prepares a child execution.
func (r *SQLRecorder) RegisterSourceUnit(ctx context.Context, programID string, source toolcontract.ProgramSource, nodes []toolcontract.ProgramNode) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	pin := source.Pin
	_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_sources (program_id,source_unit_id,source_id,revision,representation,sha256,start_byte,end_byte,detail_ref) VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(program_id,source_unit_id) DO UPDATE SET source_id=excluded.source_id,revision=excluded.revision,representation=excluded.representation,sha256=excluded.sha256,start_byte=excluded.start_byte,end_byte=excluded.end_byte,detail_ref=excluded.detail_ref`, programID, source.UnitID, pin.SourceID, pin.Revision, pin.Representation, pin.SHA256, pin.StartByte, pin.EndByte, source.DetailReference)
	if err != nil {
		return err
	}
	for _, node := range nodes {
		_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_nodes (program_id,node_id,source_unit_id,start_byte,end_byte,line,column_number) VALUES (?,?,?,?,?,?,?) ON CONFLICT(program_id,node_id) DO NOTHING`, programID, node.ID, node.SourceUnitID, node.Span.StartByte, node.Span.EndByte, node.Span.Line, node.Span.Column)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PrepareChild records the independently addressed dynamic execution before
// approval, including rejected admission and held calls. Reuse its ID on resume.
func (r *SQLRecorder) PrepareChild(ctx context.Context, in toolcontract.ProgramChildStart) error {
	if err := validateChildStart(in); err != nil {
		return err
	}
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertProgramChild(ctx, tx, in); err != nil {
		return err
	}
	return tx.Commit()
}

func insertProgramChild(ctx context.Context, tx *sql.Tx, in toolcontract.ProgramChildStart) error {
	if err := validateChildStart(in); err != nil {
		return err
	}
	var err error
	if err := validateChildParent(ctx, tx, in); err != nil {
		return err
	}
	facts := in.Definition.ReadOnlyFacts()
	identity := in.Invocation.Identity
	scope, err := json.Marshal(in.Invocation.Scope)
	if err != nil {
		return err
	}
	gap := ""
	if in.NativeGap != nil {
		encoded, err := json.Marshal(in.NativeGap)
		if err != nil {
			return err
		}
		gap = string(encoded)
	}
	var definitionPresent int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM invocation_program_definitions WHERE program_id=? AND definition_digest=?`, identity.ProgramID, in.Definition.Digest()).Scan(&definitionPresent); err != nil {
		return err
	}
	events := int64(2)
	bytes := int64(len(identity.ExecutionID) + len(identity.NodeID) + len(identity.ParentExecutionID) + len(in.Invocation.ActorID) + len(scope) + len(facts.Identity) + len(in.Definition.Digest()) + len(in.ExpandedInputs.Representation()) + len(in.ExpandedInputs.ArgumentsDigest()) + len(in.ArgumentsReference) + len(in.Canonical) + len(facts.Contract.Owner) + len(facts.Contract.Lifecycle.String()) + len(gap))
	if definitionPresent == 0 {
		events++
		bytes += int64(len(in.Definition.Serialized()))
	}
	var classes []byte
	if in.StartOwner != nil {
		classes, err = json.Marshal(in.StartOwner.Effects().Names())
		if err != nil {
			return err
		}
		events++
		bytes += int64(len(in.ExpandedInputs.ArgumentsDigest()) + len(in.ArgumentsReference) + len(in.ExpandedInputs.Representation()) + len(in.StartOwner.Command()) + len(in.StartOwner.Mode()) + len(classes))
	}
	if err := chargeProgramTrace(ctx, tx, identity.ProgramID, events, bytes, traceChargeChildStart); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_definitions (program_id,definition_digest,operation_id,owner,lifecycle,definition_json) VALUES (?,?,?,?,?,?) ON CONFLICT (program_id,definition_digest) DO NOTHING`, identity.ProgramID, in.Definition.Digest(), facts.Identity, facts.Contract.Owner, facts.Contract.Lifecycle.String(), in.Definition.Serialized())
	if err != nil {
		return fmt.Errorf("record program definition: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if in.StartOwner != nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,canonical,state,owner_started,effect_certainty,reviewed_arguments_digest,reviewed_arguments_ref,reviewed_arguments_representation,native_command,effect_mode,effect_classes_json,owner,lifecycle,native_gap_json,started_at) VALUES (?,?,?,(SELECT COALESCE(MAX(ordinal),0)+1 FROM invocation_program_executions WHERE program_id=?),?,?,?,?,?,?,?,?,?,'running',1,'unknown',?,?,?,?,?,?,?,?,?,?)`, identity.ExecutionID, identity.ProgramID, identity.NodeID, identity.ProgramID, identity.ParentExecutionID, in.Invocation.ActorID, string(scope), facts.Identity, in.Definition.Digest(), in.ExpandedInputs.Representation(), in.ExpandedInputs.ArgumentsDigest(), in.ArgumentsReference, in.Canonical, in.ExpandedInputs.ArgumentsDigest(), in.ArgumentsReference, in.ExpandedInputs.Representation(), in.StartOwner.Command(), in.StartOwner.Mode(), string(classes), facts.Contract.Owner, facts.Contract.Lifecycle.String(), gap, now)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO invocation_program_executions (id,program_id,node_id,ordinal,parent_execution_id,actor_id,scope_json,operation_id,definition_digest,arguments_representation,arguments_digest,arguments_ref,canonical,state,owner,lifecycle,native_gap_json,started_at) VALUES (?,?,?,(SELECT COALESCE(MAX(ordinal),0)+1 FROM invocation_program_executions WHERE program_id=?),?,?,?,?,?,?,?,?,?,'prepared',?,?,?,?)`, identity.ExecutionID, identity.ProgramID, identity.NodeID, identity.ProgramID, identity.ParentExecutionID, in.Invocation.ActorID, string(scope), facts.Identity, in.Definition.Digest(), in.ExpandedInputs.Representation(), in.ExpandedInputs.ArgumentsDigest(), in.ArgumentsReference, in.Canonical, facts.Contract.Owner, facts.Contract.Lifecycle.String(), gap, now)
	}
	if err != nil {
		return fmt.Errorf("prepare program child: %w", err)
	}
	return nil
}

// ReachNode records that a run came to a statement or a part of one. The
// evaluator alone knows this; a prepared execution does not show it.
func (r *SQLRecorder) ReachNode(ctx context.Context, programID, nodeID string) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	result, err := r.database.ExecContext(ctx, `UPDATE invocation_program_nodes SET state='reached' WHERE program_id=? AND node_id=?`, programID, nodeID)
	if err != nil {
		return err
	}
	return oneProgramTransition(result)
}

func validateChildParent(ctx context.Context, tx *sql.Tx, in toolcontract.ProgramChildStart) error {
	var parent, root, session, catalog, unit, receiptToolCall string
	var state api.CommandProgramState
	var receiptStatus api.InvocationStatus
	var start, end int64
	var line, column int
	var receiptInvoked sql.NullBool
	id := in.Invocation.Identity
	err := tx.QueryRowContext(ctx, `SELECT p.parent_receipt_id,p.root_execution_id,r.session_id,p.state,p.catalog_digest,n.source_unit_id,n.start_byte,n.end_byte,n.line,n.column_number,r.status,r.tool_call_id,r.invoked FROM invocation_programs p JOIN invocation_receipts r ON r.id=p.parent_receipt_id JOIN invocation_program_nodes n ON n.program_id=p.id AND n.node_id=? WHERE p.id=? AND p.syntax_validated=1`, id.NodeID, id.ProgramID).Scan(&parent, &root, &session, &state, &catalog, &unit, &start, &end, &line, &column, &receiptStatus, &receiptToolCall, &receiptInvoked)
	if err != nil {
		return fmt.Errorf("child program identity: %w", err)
	}
	v := in.Invocation
	if parent != in.ParentReceiptID || session != v.SessionID || catalog != v.CatalogDigest || unit != v.SourceUnitID || start != int64(v.Span.StartByte) || end != int64(v.Span.EndByte) || line != v.Span.Line || column != v.Span.Column || !state.IsActive() {
		return fmt.Errorf("child differs from its retained program")
	}
	if in.StartOwner != nil {
		ownerIn := in.StartOwner.Invocation()
		if in.ModelToolCallID == "" || (receiptStatus != api.InvocationStatusRunning && (receiptStatus != api.InvocationStatusCompleted || !receiptInvoked.Valid || !receiptInvoked.Bool)) || receiptToolCall != in.ModelToolCallID || ownerIn.Identity != v.Identity || ownerIn.ActorID != v.ActorID || ownerIn.Scope != v.Scope || in.StartOwner.Definition().Digest() != in.Definition.Digest() {
			return fmt.Errorf("child owner start differs from its retained program")
		}
	}
	if id.ParentExecutionID == root {
		return nil
	}
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM invocation_program_executions WHERE program_id=? AND id=?`, id.ProgramID, id.ParentExecutionID).Scan(&present)
	if err != nil {
		return fmt.Errorf("child requires an actual execution parent: %w", err)
	}
	return nil
}
