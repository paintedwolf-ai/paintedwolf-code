package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// messageFromRow maps a generated messages row onto the wire type.
func messageFromRow(r db.ListSessionMessagesRow) (api.Message, error) {
	msg := api.Message{
		ID:                   r.ID,
		Role:                 api.MessageRole(r.Role),
		Content:              r.Content,
		Origin:               api.MessageOrigin(r.Origin),
		Authority:            api.ContentAuthority(r.Authority),
		TrustTier:            api.ContentTrustTier(r.TrustTier),
		AuthorPersonID:       db.StringFromNull(r.AuthorPersonID),
		Seq:                  r.Seq,
		Ord:                  r.Ord,
		DraftVersionCount:    int(r.DraftVersionCount),
		DraftStatus:          api.DraftStatus(strings.TrimSpace(r.DraftStatus)),
		Visibility:           api.MessageVisibility(r.Visibility),
		Kind:                 api.MessageKind(r.Kind),
		HostSignalID:         r.HostSignalID,
		WorkerID:             db.StringFromNull(r.WorkerJobID),
		WorkflowRunID:        db.StringFromNull(r.WorkflowRunID),
		CompactionCheckpoint: r.CompactionCheckpoint != 0,
		NoteCarrierID:        r.NoteCarrierID,
	}
	for _, column := range messageJSONColumns {
		field := column.field(&msg)
		// An unreadable column reads as absent rather than failing the transcript.
		if err := db.UnmarshalJSON(*column.cell(&r), field); err != nil {
			reflect.ValueOf(field).Elem().SetZero()
		}
	}
	navigationRefs, navigationErr := sourceref.DecodeMetadata(r.NavigationRefsJson)
	if navigationErr != nil {
		return api.Message{}, navigationErr
	}
	msg.NavigationRefs = navigationRefs.Refs
	// Metadata stored for navigation alone carries an empty context, which reads
	// as none, as the row's events publish it.
	if context := navigationRefs.Context; r.NavigationRefsJson.Valid && (len(context.Locations) > 0 || context.Truncated || context.View != nil) {
		msg.SourceContext = &context
	}
	var err error
	msg.CreatedAt, err = db.ParseTime(r.Ts)
	return msg, err
}

func insertMessage(ctx context.Context, q *db.Queries, sessionID string, msg api.Message) error {
	msg = api.NormalizeMessageProvenance(msg)
	encoded, err := encodeMessageJSONFields(msg)
	if err != nil {
		return err
	}
	err = q.InsertMessage(ctx, db.InsertMessageParams{
		ID:                      msg.ID,
		EntryID:                 msg.ID,
		SessionID:               sessionID,
		Role:                    string(msg.Role),
		Content:                 msg.Content,
		Origin:                  string(msg.Origin),
		Authority:               string(msg.Authority),
		TrustTier:               string(msg.TrustTier),
		AuthorPersonID:          db.NullString(msg.AuthorPersonID),
		ContentPartsJson:        encoded.ContentPartsJson,
		HostSecretRedactionJson: encoded.HostSecretRedactionJson,
		Kind:                    string(msg.Kind),
		HostSignalID:            msg.HostSignalID,
		WorkerJobID:             db.NullString(msg.WorkerID),
		WorkflowRunID:           db.NullString(msg.WorkflowRunID),
		WorkflowBoundaryJson:    encoded.WorkflowBoundaryJson,
		ProgressCompleteJson:    encoded.ProgressCompleteJson,
		ProgressUpdateJson:      encoded.ProgressUpdateJson,
		WorkflowFeedbackJson:    encoded.WorkflowFeedbackJson,
		WorkflowExplainJson:     encoded.WorkflowExplainJson,
		IndexWarmingJson:        encoded.IndexWarmingJson,
		BlueprintJson:           encoded.BlueprintJson,
		CompletionReportJson:    encoded.CompletionReportJson,
		NoteCarrierID:           msg.NoteCarrierID,
		ArtifactIdsJson:         encoded.ArtifactIdsJson,
		EvidenceHandlesJson:     encoded.EvidenceHandlesJson,
		ToolCallsJson:           encoded.ToolCallsJson,
		ToolResultJson:          encoded.ToolResultJson,
		WorkerSummaryJson:       encoded.WorkerSummaryJson,
		GroundingJson:           encoded.GroundingJson,
		NavigationRefsJson:      encoded.NavigationRefsJson,
		CompactedChunkJson:      encoded.CompactedChunkJson,
		CompactionCheckpoint:    int64(boolToInt(msg.CompactionCheckpoint)),
		Visibility:              messageVisibilityColumn(msg.Visibility),
		DraftVersionCount:       int64(msg.DraftVersionCount),
		DraftStatus:             string(msg.DraftStatus),
		Seq:                     msg.Seq,
		Ord:                     msg.Ord,
		Ts:                      timelayout.Format(msg.CreatedAt),
		ReasoningJson:           encoded.ReasoningJson,
	})
	return err
}

// messageJSONColumn declares one JSON column of the messages table and the
// message field it stores. An updatable column is rewritten when a message is
// replaced; the others keep what the message was created with.
type messageJSONColumn struct {
	name      string
	field     func(*api.Message) any
	cell      func(*db.ListSessionMessagesRow) *sql.NullString
	updatable bool
}

const hostSecretRedactionColumn = "host_secret_redaction"

// messageJSONColumns is the one list of JSON columns the message codec reads
// and writes; navigation_refs pairs two fields and has its own codec.
var messageJSONColumns = []messageJSONColumn{
	{"tool_calls", func(m *api.Message) any { return &m.ToolCalls }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ToolCallsJson }, true},
	{hostSecretRedactionColumn, func(m *api.Message) any { return &m.HostSecretRedaction }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.HostSecretRedactionJson }, true},
	{"content_parts", func(m *api.Message) any { return &m.ContentParts }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ContentPartsJson }, true},
	{"tool_result", func(m *api.Message) any { return &m.ToolResult }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ToolResultJson }, true},
	{"worker_summary", func(m *api.Message) any { return &m.WorkerSummary }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.WorkerSummaryJson }, true},
	{"grounding", func(m *api.Message) any { return &m.Grounding }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.GroundingJson }, true},
	{"compacted_chunk", func(m *api.Message) any { return &m.CompactedChunk }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.CompactedChunkJson }, true},
	{"workflow_boundary", func(m *api.Message) any { return &m.WorkflowBoundary }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.WorkflowBoundaryJson }, false},
	{"progress_complete", func(m *api.Message) any { return &m.ProgressComplete }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ProgressCompleteJson }, false},
	{"progress_update", func(m *api.Message) any { return &m.ProgressUpdate }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ProgressUpdateJson }, false},
	{"workflow_feedback", func(m *api.Message) any { return &m.WorkflowFeedback }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.WorkflowFeedbackJson }, true},
	{"workflow_explain", func(m *api.Message) any { return &m.WorkflowExplain }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.WorkflowExplainJson }, false},
	{"index_warming", func(m *api.Message) any { return &m.IndexWarming }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.IndexWarmingJson }, false},
	{"completion_report", func(m *api.Message) any { return &m.CompletionReport }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.CompletionReportJson }, true},
	{"blueprint", func(m *api.Message) any { return &m.Blueprint }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.BlueprintJson }, true},
	{"artifact_ids", func(m *api.Message) any { return &m.ArtifactIDs }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ArtifactIdsJson }, true},
	{"evidence_handles", func(m *api.Message) any { return &m.EvidenceHandles }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.EvidenceHandlesJson }, true},
	{"reasoning", func(m *api.Message) any { return &m.ModelReasoning }, func(r *db.ListSessionMessagesRow) *sql.NullString { return &r.ReasoningJson }, true},
}

// updateMessageColumnsSQL rewrites the updatable JSON columns of one message.
var updateMessageColumnsSQL = func() string {
	var sets []string
	for _, column := range messageJSONColumns {
		if column.updatable {
			sets = append(sets, column.name+"_json = ?")
		}
	}
	return "UPDATE messages SET " + strings.Join(sets, ", ") + " WHERE session_id = ? AND id = ?"
}()

func updateMessageJSONColumns(ctx context.Context, tx *sql.Tx, sessionID, messageID string, encoded db.ListSessionMessagesRow) error {
	var args []any
	for _, column := range messageJSONColumns {
		if column.updatable {
			args = append(args, *column.cell(&encoded))
		}
	}
	_, err := tx.ExecContext(ctx, updateMessageColumnsSQL, append(args, sessionID, messageID)...)
	return err
}

// ErrMessageColumnUnreadable refuses a change that would replace stored data
// the host cannot read.
var ErrMessageColumnUnreadable = errors.New("stored message column cannot be read")

// keepUnreadableColumns puts the stored text of every column that cannot be
// read back into a changed row. The change saw such a column as absent, so a
// value it wrote there is refused. A rescreen may still replace the record of
// what was withheld, because withholding a secret must not fail on that record.
func keepUnreadableColumns(row db.ListSessionMessagesRow, encoded *db.ListSessionMessagesRow, rescreen bool, screen func(string) string) error {
	for _, column := range messageJSONColumns {
		raw := *column.cell(&row)
		if !column.updatable || db.UnmarshalJSON(raw, column.field(&api.Message{})) == nil {
			continue
		}
		cell := column.cell(encoded)
		if cell.Valid {
			if rescreen && column.name == hostSecretRedactionColumn {
				continue
			}
			return fmt.Errorf("%w: %s", ErrMessageColumnUnreadable, column.name)
		}
		if screen != nil {
			raw.String = screen(raw.String)
			// The column takes only JSON, and screening can break its quoting.
			if !json.Valid([]byte(raw.String)) {
				quoted, err := json.Marshal(raw.String)
				if err != nil {
					return fmt.Errorf("keep message %s: %w", column.name, err)
				}
				raw.String = string(quoted)
			}
		}
		*cell = raw
	}
	return nil
}

// encodeMessageJSONFields encodes every declared JSON column into the row shape.
func encodeMessageJSONFields(msg api.Message) (db.ListSessionMessagesRow, error) {
	var encoded db.ListSessionMessagesRow
	for _, column := range messageJSONColumns {
		value, err := db.MarshalJSON(reflect.ValueOf(column.field(&msg)).Elem().Interface())
		if err != nil {
			return db.ListSessionMessagesRow{}, fmt.Errorf("encode message %s: %w", column.name, err)
		}
		*column.cell(&encoded) = value
	}
	refs, err := sourceref.EncodeMetadata(msg.NavigationRefs, msg.SourceContext)
	if err != nil {
		return db.ListSessionMessagesRow{}, fmt.Errorf("encode message navigation_refs: %w", err)
	}
	encoded.NavigationRefsJson = refs
	return encoded, nil
}

// nextTranscriptSeq advances the transcript mutation clock.
func nextTranscriptSeq(ctx context.Context, q *db.Queries, sessionID string) (int64, error) {
	if err := q.BumpSessionTranscriptSeq(ctx, sessionID); err != nil {
		return 0, err
	}
	return q.GetSessionTranscriptSeq(ctx, sessionID)
}

// nextTranscriptOrd advances the immutable creation order.
func nextTranscriptOrd(ctx context.Context, q *db.Queries, sessionID string) (int64, error) {
	if err := q.BumpSessionTranscriptOrd(ctx, sessionID); err != nil {
		return 0, err
	}
	return q.GetSessionTranscriptOrd(ctx, sessionID)
}

func messageVisibilityColumn(v api.MessageVisibility) string {
	switch strings.TrimSpace(string(v)) {
	case string(api.MessageVisibilityInternal):
		return string(api.MessageVisibilityInternal)
	default:
		return string(api.MessageVisibilityTranscript)
	}
}
