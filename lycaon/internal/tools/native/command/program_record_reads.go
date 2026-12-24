package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnreadMessages keeps the messages that sessionID receives and has yet to read.
type UnreadMessages func(ctx context.Context, sessionID string, messages []api.CommandMessageRead) ([]api.CommandMessageRead, error)

// messageRow is one output range that carries a message row, or the screening
// notice that replaced part of one.
type messageRow struct {
	message    api.CommandMessageRead
	mapping    toolcontract.StreamSourceMapping
	start, end int64
}

// messageRows are the unread message rows in one screened stream.
type messageRows struct {
	rows     []messageRow
	screened []messageRow
	// limit is the output budget; a longer row never fits one result.
	limit int
}

// readRelationMessage names the message a record pin of a relation with read
// columns carries.
func readRelationMessage(sourceID string) (recordrelations.Relation, api.CommandMessageRead, bool) {
	name, identity, ok := evidence.ParseRecordSourcePin(sourceID)
	if !ok {
		return recordrelations.Relation{}, api.CommandMessageRead{}, false
	}
	rel, ok := recordrelations.Lookup(name)
	if !ok || !rel.ReadColumns.Declared() {
		return recordrelations.Relation{}, api.CommandMessageRead{}, false
	}
	parts := strings.Split(identity, "/")
	if len(parts) != 3 {
		return recordrelations.Relation{}, api.CommandMessageRead{}, false
	}
	worker, workerErr := url.PathUnescape(parts[0])
	round, roundErr := strconv.ParseInt(parts[1], 10, 64)
	seq, seqErr := strconv.ParseInt(parts[2], 10, 64)
	if workerErr != nil || roundErr != nil || seqErr != nil || worker == "" {
		return recordrelations.Relation{}, api.CommandMessageRead{}, false
	}
	return rel, api.CommandMessageRead{WorkerID: worker, Round: round, Seq: seq}, true
}

// messageRowsIn finds the unread messages in a stream. A redacted stream keeps
// no mappings, so its rows can only be screened.
func (r *ProgramRuntime) messageRowsIn(ctx context.Context, run *programRun, output *screenedProgramOutput, mappings []toolcontract.StreamSourceMapping) (messageRows, error) {
	out := messageRows{limit: CommandOutputBudget(run.tc.Host.ModelContextWindow)}
	if r.UnreadMessages == nil || output.name != "stdout" {
		return out, nil
	}
	if output.redacted {
		raw, err := output.stream.snapshotMappings(ctx, output.stream.Len())
		if err != nil {
			return messageRows{}, err
		}
		defer func() { _ = raw.Close() }()
		out.screened = screenedMessageRows(raw.Mappings, output.redactions)
	} else {
		for _, m := range mappings {
			if _, message, ok := readRelationMessage(m.Source.SourceID); ok {
				out.rows = append(out.rows, messageRow{message: message, mapping: m, start: m.OutputStartByte, end: m.OutputEndByte})
			}
		}
	}
	if err := out.keepUnread(ctx, run.tc.Identity.SessionID, r.UnreadMessages); err != nil {
		return messageRows{}, err
	}
	return out, nil
}

func screenedMessageRows(mappings []toolcontract.StreamSourceMapping, redactions []secretmatch.StreamSpan) []messageRow {
	var out []messageRow
	for _, m := range mappings {
		_, message, ok := readRelationMessage(m.Source.SourceID)
		if !ok {
			continue
		}
		for _, span := range redactions {
			if span.InputStart < m.OutputEndByte && span.InputEnd > m.OutputStartByte {
				out = append(out, messageRow{message: message, mapping: m, start: span.OutputStart, end: span.OutputEnd})
			}
		}
	}
	return out
}

func (m *messageRows) keepUnread(ctx context.Context, sessionID string, unread UnreadMessages) error {
	seen := map[api.CommandMessageRead]bool{}
	var messages []api.CommandMessageRead
	for _, rows := range [][]messageRow{m.rows, m.screened} {
		for _, row := range rows {
			if !seen[row.message] {
				seen[row.message] = true
				messages = append(messages, row.message)
			}
		}
	}
	if len(messages) == 0 {
		return nil
	}
	kept, err := unread(ctx, sessionID, messages)
	if err != nil {
		return fmt.Errorf("check unread messages: %w", err)
	}
	keep := make(map[api.CommandMessageRead]bool, len(kept))
	for _, message := range kept {
		keep[message] = true
	}
	filter := func(rows []messageRow) []messageRow {
		var out []messageRow
		for _, row := range rows {
			if keep[row.message] {
				out = append(out, row)
			}
		}
		return out
	}
	m.rows, m.screened = filter(m.rows), filter(m.screened)
	return nil
}

// delivered classifies each message by what the delivered parts hold of it. One
// whole copy completes a message, whatever else is cut or screened.
func (m messageRows) delivered(ctx context.Context, memory *toolcontract.ProgramMemory, parts []deliveredOutputPart) ([]api.CommandMessageRead, error) {
	if len(m.rows) == 0 && len(m.screened) == 0 {
		return nil, nil
	}
	var order []api.CommandMessageRead
	states := map[api.CommandMessageRead]api.CommandMessageRead{}
	state := func(message api.CommandMessageRead, state, command string) {
		current, seen := states[message]
		if !seen {
			order = append(order, message)
		}
		if seen && (current.State == toolcontract.MessageReadComplete || state == toolcontract.MessageReadIncomplete) {
			return
		}
		next := message
		next.State, next.ReadCommand = state, command
		states[message] = next
	}
	for _, part := range parts {
		partEnd := part.start + int64(len(part.data))
		for _, row := range m.screened {
			if row.start < partEnd && row.end > part.start {
				state(row.message, toolcontract.MessageReadBlocked, "")
			}
		}
		mappings := make([]toolcontract.StreamSourceMapping, 0, len(m.rows))
		for _, row := range m.rows {
			mappings = append(mappings, row.mapping)
		}
		window, err := commandprogram.ProjectStreamMappings(ctx, memory, mappings, part.start, int64(len(part.data)), commandprogram.MappingExactSlice)
		if err != nil {
			return nil, fmt.Errorf("project message rows: %w", err)
		}
		for _, group := range groupNumberedDeliveries(window.Mappings) {
			rel, message, ok := readRelationMessage(group[0].Source.SourceID)
			if !ok {
				continue
			}
			lines := make([]evidence.DeliveredLine, 0, len(group))
			for _, fragment := range group {
				lines = append(lines, evidence.DeliveredLine{Mapping: fragment, Bytes: part.data[fragment.OutputStartByte:fragment.OutputEndByte]})
			}
			if merged, body, ok := joinRecordFragments(lines); ok && evidence.ConfirmRecordRow(merged.Source, body, merged) == nil {
				state(message, toolcontract.MessageReadComplete, "")
				continue
			}
			command := ""
			if group[0].Source.EndByte <= int64(m.limit) {
				command = recordrelations.ReadRowCommand(rel, message.WorkerID, message.Round, message.Seq)
			}
			state(message, toolcontract.MessageReadIncomplete, command)
		}
		_ = window.Close()
	}
	out := make([]api.CommandMessageRead, 0, len(order))
	for _, message := range order {
		out = append(out, states[message])
	}
	return out, nil
}

// readCommand names the first message the parts cut that one command can read.
func (m messageRows) readCommand(ctx context.Context, memory *toolcontract.ProgramMemory, parts []deliveredOutputPart) (string, error) {
	messages, err := m.delivered(ctx, memory, parts)
	if err != nil {
		return "", err
	}
	for _, message := range messages {
		if message.State == toolcontract.MessageReadIncomplete && message.ReadCommand != "" {
			return message.ReadCommand, nil
		}
	}
	return "", nil
}

// messageReads states what the delivered streams carry of unread messages.
func (outputs screenedProgramOutputs) messageReads(ctx context.Context, memory *toolcontract.ProgramMemory) (*api.CommandMessageReads, error) {
	for _, output := range outputs {
		messages, err := output.sample.messages.delivered(ctx, memory, output.ranges)
		if err != nil {
			return nil, err
		}
		if len(messages) == 0 {
			continue
		}
		digest := sha256.Sum256([]byte(output.inline))
		return &api.CommandMessageReads{StdoutDigest: hex.EncodeToString(digest[:]), Messages: messages}, nil
	}
	return nil, nil
}
