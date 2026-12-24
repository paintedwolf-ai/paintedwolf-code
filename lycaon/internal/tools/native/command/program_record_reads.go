package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnreadRecords keeps the records addressed to sessionID that it has yet to read.
type UnreadRecords func(ctx context.Context, sessionID string, records []api.CommandRecordRead) ([]api.CommandRecordRead, error)

// recordRow is one output range that carries a readable record, or the screening
// notice that replaced part of one.
type recordRow struct {
	record    api.CommandRecordRead
	mapping    toolcontract.StreamSourceMapping
	start, end int64
}

// recordRows are the unread records in one screened stream.
type recordRows struct {
	rows     []recordRow
	screened []recordRow
	// limit is the output budget; a longer row never fits one result.
	limit int
}

// readableRecord names the record a source pin of a relation with read columns
// carries.
func readableRecord(sourceID string) (recordrelations.Relation, api.CommandRecordRead, bool) {
	name, identity, ok := evidence.ParseRecordSourcePin(sourceID)
	if !ok {
		return recordrelations.Relation{}, api.CommandRecordRead{}, false
	}
	rel, ok := recordrelations.Lookup(name)
	if !ok || !rel.ReadColumns.Declared() {
		return recordrelations.Relation{}, api.CommandRecordRead{}, false
	}
	if _, ok := rel.SplitIdentity(identity); !ok {
		return recordrelations.Relation{}, api.CommandRecordRead{}, false
	}
	return rel, api.CommandRecordRead{Relation: name, Identity: identity}, true
}

// recordRowsIn finds the unread records in a stream. A redacted stream keeps
// no mappings, so its rows can only be screened.
func (r *ProgramRuntime) recordRowsIn(ctx context.Context, run *programRun, output *screenedProgramOutput, mappings []toolcontract.StreamSourceMapping) (recordRows, error) {
	out := recordRows{limit: CommandOutputBudget(run.tc.Host.ModelContextWindow)}
	if r.UnreadRecords == nil || output.name != "stdout" {
		return out, nil
	}
	if output.redacted {
		raw, err := output.stream.snapshotMappings(ctx, output.stream.Len())
		if err != nil {
			return recordRows{}, err
		}
		defer func() { _ = raw.Close() }()
		out.screened = screenedRecordRows(raw.Mappings, output.redactions)
	} else {
		for _, m := range mappings {
			if _, record, ok := readableRecord(m.Source.SourceID); ok {
				out.rows = append(out.rows, recordRow{record: record, mapping: m, start: m.OutputStartByte, end: m.OutputEndByte})
			}
		}
	}
	if err := out.keepUnread(ctx, run.tc.Identity.SessionID, r.UnreadRecords); err != nil {
		return recordRows{}, err
	}
	return out, nil
}

func screenedRecordRows(mappings []toolcontract.StreamSourceMapping, redactions []secretmatch.StreamSpan) []recordRow {
	var out []recordRow
	for _, m := range mappings {
		_, record, ok := readableRecord(m.Source.SourceID)
		if !ok {
			continue
		}
		for _, span := range redactions {
			if span.InputStart < m.OutputEndByte && span.InputEnd > m.OutputStartByte {
				out = append(out, recordRow{record: record, mapping: m, start: span.OutputStart, end: span.OutputEnd})
			}
		}
	}
	return out
}

func (m *recordRows) keepUnread(ctx context.Context, sessionID string, unread UnreadRecords) error {
	seen := map[api.CommandRecordRead]bool{}
	var records []api.CommandRecordRead
	for _, rows := range [][]recordRow{m.rows, m.screened} {
		for _, row := range rows {
			if !seen[row.record] {
				seen[row.record] = true
				records = append(records, row.record)
			}
		}
	}
	if len(records) == 0 {
		return nil
	}
	kept, err := unread(ctx, sessionID, records)
	if err != nil {
		return fmt.Errorf("check unread records: %w", err)
	}
	keep := make(map[api.CommandRecordRead]bool, len(kept))
	for _, record := range kept {
		keep[record] = true
	}
	filter := func(rows []recordRow) []recordRow {
		var out []recordRow
		for _, row := range rows {
			if keep[row.record] {
				out = append(out, row)
			}
		}
		return out
	}
	m.rows, m.screened = filter(m.rows), filter(m.screened)
	return nil
}

// delivered classifies each record by what the delivered parts hold of it. One
// whole copy completes a record, whatever else is cut or screened.
func (m recordRows) delivered(ctx context.Context, memory *toolcontract.ProgramMemory, parts []deliveredOutputPart) ([]api.CommandRecordRead, error) {
	if len(m.rows) == 0 && len(m.screened) == 0 {
		return nil, nil
	}
	var order []api.CommandRecordRead
	states := map[api.CommandRecordRead]api.CommandRecordRead{}
	state := func(record api.CommandRecordRead, state, command string) {
		current, seen := states[record]
		if !seen {
			order = append(order, record)
		}
		if seen && (current.State == toolcontract.RecordReadComplete || state == toolcontract.RecordReadIncomplete) {
			return
		}
		next := record
		next.State, next.ReadCommand = state, command
		states[record] = next
	}
	for _, part := range parts {
		partEnd := part.start + int64(len(part.data))
		for _, row := range m.screened {
			if row.start < partEnd && row.end > part.start {
				state(row.record, toolcontract.RecordReadBlocked, "")
			}
		}
		mappings := make([]toolcontract.StreamSourceMapping, 0, len(m.rows))
		for _, row := range m.rows {
			mappings = append(mappings, row.mapping)
		}
		window, err := commandprogram.ProjectStreamMappings(ctx, memory, mappings, part.start, int64(len(part.data)), commandprogram.MappingExactSlice)
		if err != nil {
			return nil, fmt.Errorf("project record rows: %w", err)
		}
		for _, group := range groupNumberedDeliveries(window.Mappings) {
			rel, record, ok := readableRecord(group[0].Source.SourceID)
			if !ok {
				continue
			}
			lines := make([]evidence.DeliveredLine, 0, len(group))
			for _, fragment := range group {
				lines = append(lines, evidence.DeliveredLine{Mapping: fragment, Bytes: part.data[fragment.OutputStartByte:fragment.OutputEndByte]})
			}
			if merged, body, ok := joinRecordFragments(lines); ok && evidence.ConfirmRecordRow(merged.Source, body, merged) == nil {
				state(record, toolcontract.RecordReadComplete, "")
				continue
			}
			command := ""
			if parts, ok := rel.SplitIdentity(record.Identity); ok && group[0].Source.EndByte <= int64(m.limit) {
				command = recordrelations.ReadRowCommand(rel, parts...)
			}
			state(record, toolcontract.RecordReadIncomplete, command)
		}
		_ = window.Close()
	}
	out := make([]api.CommandRecordRead, 0, len(order))
	for _, record := range order {
		out = append(out, states[record])
	}
	return out, nil
}

// readCommand names the first record the parts cut that one command can read.
func (m recordRows) readCommand(ctx context.Context, memory *toolcontract.ProgramMemory, parts []deliveredOutputPart) (string, error) {
	records, err := m.delivered(ctx, memory, parts)
	if err != nil {
		return "", err
	}
	for _, record := range records {
		if record.State == toolcontract.RecordReadIncomplete && record.ReadCommand != "" {
			return record.ReadCommand, nil
		}
	}
	return "", nil
}

// recordReads states what the delivered streams carry of unread records.
func (outputs screenedProgramOutputs) recordReads(ctx context.Context, memory *toolcontract.ProgramMemory) (*api.CommandRecordReads, error) {
	for _, output := range outputs {
		records, err := output.sample.records.delivered(ctx, memory, output.ranges)
		if err != nil {
			return nil, err
		}
		if len(records) == 0 {
			continue
		}
		digest := sha256.Sum256([]byte(output.inline))
		return &api.CommandRecordReads{StdoutDigest: hex.EncodeToString(digest[:]), Records: records}, nil
	}
	return nil, nil
}
