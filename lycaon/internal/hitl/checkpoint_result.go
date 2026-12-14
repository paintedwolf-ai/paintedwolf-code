package hitl

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// storedCheckpointResult is the one stored shape of checkpoints.result_json:
// each kind's resolution under its own key. Every released build wrote this
// shape or NULL, and nothing else is read.
type storedCheckpointResult struct {
	Tool         *DecisionResult      `json:"tool,omitempty"`
	ContentApply *ContentApplyResolve `json:"content_apply,omitempty"`
}

// checkpointResultJSON encodes a resolution; no resolution stores NULL.
func checkpointResultJSON(result *DecisionResult, contentResult *ContentApplyResolve) (sql.NullString, error) {
	if result == nil && contentResult == nil {
		return sql.NullString{}, nil
	}
	encoded, err := db.MarshalJSON(storedCheckpointResult{Tool: result, ContentApply: contentResult})
	if err != nil {
		return sql.NullString{}, fmt.Errorf("marshal result: %w", err)
	}
	return encoded, nil
}

// decodeCheckpointResult reads the stored shape and refuses any other.
func decodeCheckpointResult(stored sql.NullString) (*DecisionResult, *ContentApplyResolve, error) {
	if !stored.Valid || strings.TrimSpace(stored.String) == "" {
		return nil, nil, nil
	}
	raw := bytes.TrimSpace([]byte(stored.String))
	if raw[0] != '{' {
		return nil, nil, fmt.Errorf("unrecognized stored shape: expected JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var wrapper struct {
		Tool         json.RawMessage `json:"tool"`
		ContentApply json.RawMessage `json:"content_apply"`
	}
	if err := decoder.Decode(&wrapper); err != nil {
		return nil, nil, fmt.Errorf("unrecognized stored shape: %w", err)
	}
	var trailing struct{}
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, nil, fmt.Errorf("unrecognized stored shape: trailing JSON data")
		}
		return nil, nil, fmt.Errorf("unrecognized stored shape: trailing data: %w", err)
	}
	var out storedCheckpointResult
	if toolRaw := bytes.TrimSpace(wrapper.Tool); len(toolRaw) > 0 && !bytes.Equal(toolRaw, []byte("null")) {
		out.Tool = &DecisionResult{}
		if err := json.Unmarshal(toolRaw, out.Tool); err != nil {
			return nil, nil, fmt.Errorf("tool result: %w", err)
		}
	}
	if contentRaw := bytes.TrimSpace(wrapper.ContentApply); len(contentRaw) > 0 && !bytes.Equal(contentRaw, []byte("null")) {
		out.ContentApply = &ContentApplyResolve{}
		if err := json.Unmarshal(contentRaw, out.ContentApply); err != nil {
			return nil, nil, fmt.Errorf("content apply result: %w", err)
		}
	}
	return out.Tool, out.ContentApply, nil
}
