// Package draftrows applies the records with which a coordinator prepares a
// workflow for its chat: it composes one, saves it in the project and proposes
// it to the user.
package draftrows

import (
	"bytes"
	"context"

	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/drafts"
)

// refusal makes what is wrong with a workflow one about its row. An error that
// decides nothing stays as it is.
func refusal(r recordrelations.WriteRequest, err error) error {
	var invalid *composition.ComposeValidationFailed
	var reject *toolrejection.ToolReject
	switch {
	case errors.As(err, &invalid):
		problems := make([]string, len(invalid.Errors))
		for i, e := range invalid.Errors {
			problems[i] = e.Field + ": " + e.Message
			if e.Replacement != "" {
				problems[i] += " " + e.Replacement
			}
		}
		return refuse(r, "invalid", map[string]any{"composition_problems": problems})
	case errors.Is(err, composition.ErrManifestMoved):
		return refuse(r, "file_changed", nil)
	case errors.Is(err, drafts.ErrNotFound):
		return refuse(r, "not_composed", nil)
	case errors.Is(err, workflowdef.ErrUnknownWorkflow):
		return refuse(r, "unknown_workflow", nil)
	case errors.As(err, &reject):
		return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: reject.Code, Data: reject.Data}
	}
	return err
}

func refuse(r recordrelations.WriteRequest, reason string, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["reason"] = reason
	return &recordrelations.RequestRefusedError{Relation: r.Relation, Position: r.Position, Code: policycode.WorkflowCompositionInvalid, Data: data}
}

// prepareEach prepares every row by itself.
func prepareEach[P any](requests []recordrelations.WriteRequest, prepare func(recordrelations.WriteRequest) (P, error)) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		prepared, err := prepare(r)
		if err != nil {
			return nil, refusal(r, err)
		}
		if out[i], err = json.Marshal(prepared); err != nil {
			return nil, fmt.Errorf("encode prepared workflow draft: %w", err)
		}
	}
	return out, nil
}

func decode[P any](r recordrelations.WriteRequest) (P, error) {
	var out P
	dec := json.NewDecoder(bytes.NewReader(r.Prepared))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: workflow draft %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return out, nil
}

// validate refuses a row that was never completed.
func validate[P any](requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decode[P](r); err != nil {
			return err
		}
	}
	return nil
}

// applyEach applies the rows in statement order.
func applyEach[P any](requests []recordrelations.WriteRequest, apply func(P) (outcome, named string, err error)) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		prepared, err := decode[P](r)
		if err != nil {
			return nil, err
		}
		outcome, named, err := apply(prepared)
		if err != nil {
			return nil, refusal(r, err)
		}
		id, _ := r.ID.(string)
		out[i] = recordcommits.RowResult{RowID: id, Changed: true, Outcome: outcome, Other: named}
	}
	return out, nil
}

// Preparer completes the rows of one relation with a function of its service.
type Preparer func(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error)

// Prepare implements recordcommits.Preparer.
func (p Preparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	return p(ctx, c, requests)
}

var (
	_ recordcommits.Service   = (*Compositions)(nil)
	_ recordcommits.Service   = (*Saves)(nil)
	_ recordcommits.Reserving = (*Saves)(nil)
	_ recordcommits.Service   = (*Proposals)(nil)
	_ recordcommits.Preparer  = Preparer(nil)
)
