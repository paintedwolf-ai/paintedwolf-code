// Package messagereads finds which unread worker messages a delivered output carries whole, cut or screened.
package messagereads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command/outputwindow"
	"github.com/lycaon/lycaon/pkg/api"
)

// Unread keeps the messages that sessionID receives and has yet to read.
type Unread func(ctx context.Context, sessionID string, messages []api.CommandMessageRead) ([]api.CommandMessageRead, error)

// row is one output range that carries a message row, or the screening notice
// that replaced part of one.
type row struct {
	message    api.CommandMessageRead
	mapping    toolcontract.StreamSourceMapping
	start, end int64
}

// Rows are the message rows in one screened stream.
type Rows struct {
	shown    []row
	screened []row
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

// Without leaves the mappings that can earn evidence. A message row can cover
// the same bytes and would part the fragments of an evidence row.
func Without(mappings []toolcontract.StreamSourceMapping) []toolcontract.StreamSourceMapping {
	return slices.DeleteFunc(slices.Clone(mappings), func(m toolcontract.StreamSourceMapping) bool {
		_, _, ok := readRelationMessage(m.Source.SourceID)
		return ok
	})
}

// Project maps body bytes into the screened output. The scanner reports
// ordered, disjoint input spans and their absolute output offsets.
func Project(mappings []toolcontract.StreamSourceMapping, redactions []secretmatch.StreamSpan) Rows {
	var out Rows
	for _, m := range mappings {
		_, message, ok := readRelationMessage(m.Source.SourceID)
		if !ok {
			continue
		}
		i, _ := slices.BinarySearchFunc(redactions, m.OutputStartByte, func(span secretmatch.StreamSpan, start int64) int {
			if span.InputEnd <= start {
				return -1
			}
			return 1
		})
		if i < len(redactions) && redactions[i].InputStart < m.OutputEndByte {
			for _, span := range redactions[i:] {
				if span.InputStart >= m.OutputEndByte {
					break
				}
				out.screened = append(out.screened, row{message: message, start: span.OutputStart, end: span.OutputEnd})
			}
			continue
		}
		if i > 0 {
			prev := redactions[i-1]
			delta := prev.OutputEnd - prev.InputEnd
			m.OutputStartByte += delta
			m.OutputEndByte += delta
		}
		out.shown = append(out.shown, row{message: message, mapping: m})
	}
	return out
}

// KeepUnread leaves the rows of the messages that sessionID has yet to read.
func (r Rows) KeepUnread(ctx context.Context, sessionID string, unread Unread) (Rows, error) {
	seen := map[api.CommandMessageRead]bool{}
	var messages []api.CommandMessageRead
	for _, row := range slices.Concat(r.shown, r.screened) {
		if !seen[row.message] {
			seen[row.message] = true
			messages = append(messages, row.message)
		}
	}
	if len(messages) == 0 {
		return Rows{}, nil
	}
	kept, err := unread(ctx, sessionID, messages)
	if err != nil {
		return Rows{}, fmt.Errorf("check unread messages: %w", err)
	}
	isRead := func(found row) bool { return !slices.Contains(kept, found.message) }
	return Rows{shown: slices.DeleteFunc(slices.Clone(r.shown), isRead), screened: slices.DeleteFunc(slices.Clone(r.screened), isRead)}, nil
}

// delivered classifies each message by what the delivered parts hold of it. One
// whole copy completes a message, whatever else is cut or screened. A row longer
// than budget never fits one result, so no command reads it.
func (r Rows) delivered(ctx context.Context, memory *toolcontract.ProgramMemory, parts []outputwindow.Part, budget int) ([]api.CommandMessageRead, error) {
	if len(r.shown) == 0 && len(r.screened) == 0 {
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
		partEnd := part.Start + int64(len(part.Data))
		for _, row := range r.screened {
			if row.start < partEnd && row.end > part.Start {
				state(row.message, toolcontract.MessageReadBlocked, "")
			}
		}
		mappings := make([]toolcontract.StreamSourceMapping, 0, len(r.shown))
		for _, row := range r.shown {
			mappings = append(mappings, row.mapping)
		}
		window, err := commandprogram.ProjectStreamMappings(ctx, memory, mappings, part.Start, int64(len(part.Data)), commandprogram.MappingExactSlice)
		if err != nil {
			return nil, fmt.Errorf("project message rows: %w", err)
		}
		// Column layout can separate body fragments with padding and
		// other cells. Only consecutive source bytes in output order join.
		for remaining := window.Mappings; len(remaining) > 0; {
			n := 1
			for n < len(remaining) && remaining[n-1].Source == remaining[n].Source && remaining[n-1].SourceEndByte == remaining[n].SourceStartByte && remaining[n-1].OutputEndByte <= remaining[n].OutputStartByte {
				n++
			}
			group := remaining[:n]
			remaining = remaining[n:]
			rel, message, ok := readRelationMessage(group[0].Source.SourceID)
			if !ok {
				continue
			}
			var body []byte
			unnumbered := true
			for _, fragment := range group {
				unnumbered = unnumbered && fragment.PrintedLine == 0
				body = append(body, part.Data[fragment.OutputStartByte:fragment.OutputEndByte]...)
			}
			merged := group[0]
			merged.OutputStartByte, merged.OutputEndByte = 0, int64(len(body))
			merged.SourceEndByte = group[len(group)-1].SourceEndByte
			if unnumbered && evidence.ConfirmRecordRow(merged.Source, body, merged) == nil {
				state(message, toolcontract.MessageReadComplete, "")
				continue
			}
			command := ""
			// ReadRowCommand selects the three identity values, three
			// separators, the body and a newline.
			overhead := len(message.WorkerID) + len(strconv.FormatInt(message.Round, 10)) + len(strconv.FormatInt(message.Seq, 10)) + 4
			if group[0].Source.EndByte <= int64(budget-overhead) {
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

// ReadCommand names the first message the parts cut that one command can read
// within budget.
func (r Rows) ReadCommand(ctx context.Context, memory *toolcontract.ProgramMemory, parts []outputwindow.Part, budget int) (string, error) {
	messages, err := r.delivered(ctx, memory, parts, budget)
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

// Reads states what the delivered output carries of the messages, or nil when
// it carries none.
func (r Rows) Reads(ctx context.Context, memory *toolcontract.ProgramMemory, parts []outputwindow.Part, budget int, delivered string) (*api.CommandMessageReads, error) {
	messages, err := r.delivered(ctx, memory, parts, budget)
	if err != nil || len(messages) == 0 {
		return nil, err
	}
	digest := sha256.Sum256([]byte(delivered))
	return &api.CommandMessageReads{StdoutDigest: hex.EncodeToString(digest[:]), Messages: messages}, nil
}
