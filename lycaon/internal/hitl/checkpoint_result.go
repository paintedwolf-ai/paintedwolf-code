package hitl

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"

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
	if !stored.Valid || stored.String == "" {
		return nil, nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(stored.String)))
	decoder.DisallowUnknownFields()
	var wrapper struct {
		Tool         json.RawMessage `json:"tool"`
		ContentApply json.RawMessage `json:"content_apply"`
	}
	if err := decoder.Decode(&wrapper); err != nil {
		return nil, nil, fmt.Errorf("unrecognized stored shape: %w", err)
	}
	var out storedCheckpointResult
	if len(wrapper.Tool) > 0 && string(wrapper.Tool) != "null" {
		out.Tool = &DecisionResult{}
		if err := json.Unmarshal(wrapper.Tool, out.Tool); err != nil {
			return nil, nil, fmt.Errorf("tool result: %w", err)
		}
	}
	if len(wrapper.ContentApply) > 0 && string(wrapper.ContentApply) != "null" {
		out.ContentApply = &ContentApplyResolve{}
		if err := json.Unmarshal(wrapper.ContentApply, out.ContentApply); err != nil {
			return nil, nil, fmt.Errorf("content apply result: %w", err)
		}
	}
	return out.Tool, out.ContentApply, nil
}
