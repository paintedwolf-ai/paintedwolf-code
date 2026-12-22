package workerops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type transitionEventKind string

const (
	transitionObserve transitionEventKind = "observe"
	transitionAllow   transitionEventKind = "allow"
	transitionAck     transitionEventKind = "ack"

	coordinationDeniedSpoolName = "coordination-denied-spool.jsonl"
)

type coordinationDeniedEvent struct {
	SessionID    string              `json:"session_id"`
	Kind         transitionEventKind `json:"kind"`
	OccurrenceID string              `json:"occurrence_id,omitempty"`
	RuleName     string              `json:"rule_name,omitempty"`
	RuleScope    string              `json:"rule_scope,omitempty"`
	RuleKey      string              `json:"rule_key,omitempty"`
	RequestID    string              `json:"request_id,omitempty"`
	ResponseID   string              `json:"response_id,omitempty"`
}

func (t *CoordinationDeniedTracker) spoolPath() string {
	dir := strings.TrimSpace(t.SpoolDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, coordinationDeniedSpoolName)
}

func (t *CoordinationDeniedTracker) appendEventLocked(ev coordinationDeniedEvent) error {
	t.dirtyEvents = append(t.dirtyEvents, ev)
	path := t.spoolPath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.Write(append(raw, '\n'))
	sErr := f.Sync()
	cErr := f.Close()
	return errors.Join(wErr, sErr, cErr)
}

func (t *CoordinationDeniedTracker) loadSpoolLocked() ([]coordinationDeniedEvent, error) {
	path := t.spoolPath()
	if path == "" {
		return append([]coordinationDeniedEvent(nil), t.dirtyEvents...), nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return append([]coordinationDeniedEvent(nil), t.dirtyEvents...), nil
	}
	if err != nil {
		return nil, err
	}
	var out []coordinationDeniedEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev coordinationDeniedEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	// Preserve any in-memory tail events whose disk append previously failed.
	if len(t.dirtyEvents) > len(out) {
		out = append(out, t.dirtyEvents[len(out):]...)
	}
	return out, nil
}

func (t *CoordinationDeniedTracker) hasPendingSpoolForSessionLocked(sessionID string) bool {
	events, err := t.loadSpoolLocked()
	if err != nil {
		// Fail closed on unreadable spool so newer transitions cannot leapfrog it.
		return true
	}
	for _, ev := range events {
		if ev.SessionID == sessionID {
			return true
		}
	}
	return false
}

func (t *CoordinationDeniedTracker) rewriteSpoolLocked(remaining []coordinationDeniedEvent) error {
	t.dirtyEvents = remaining
	path := t.spoolPath()
	if path == "" {
		return nil
	}
	if len(remaining) == 0 {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var buf strings.Builder
	for _, ev := range remaining {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(buf.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (t *CoordinationDeniedTracker) replayEventsLocked(ctx context.Context) error {
	events, err := t.loadSpoolLocked()
	if err != nil || len(events) == 0 {
		return err
	}
	bySess := map[string][]coordinationDeniedEvent{}
	var order []string
	for _, ev := range events {
		if _, seen := bySess[ev.SessionID]; !seen {
			order = append(order, ev.SessionID)
		}
		bySess[ev.SessionID] = append(bySess[ev.SessionID], ev)
	}
	var remaining []coordinationDeniedEvent
	var errs []error
	for _, sid := range order {
		sessEvents := bySess[sid]
		st, lErr := t.loadStateLocked(ctx, sid)
		if lErr != nil {
			remaining = append(remaining, sessEvents...)
			errs = append(errs, lErr)
			continue
		}
		var consumed []string
		var sessErr error
		for _, ev := range sessEvents {
			if ev.Kind == transitionAck {
				if isDelivered(st, ev.OccurrenceID, ev.RequestID, ev.ResponseID) {
					continue
				}
				committedRespID, rErr := t.committedResponseForRequest(ctx, sid, ev.RequestID)
				if rErr != nil {
					sessErr = rErr
					break
				}
				if committedRespID != "" && committedRespID == ev.ResponseID {
					if applyCommittedAck(st, ev.OccurrenceID, ev.RequestID, ev.ResponseID) {
						consumed = append(consumed, coordinationDeniedResponseKey(sid, ev.RequestID))
					}
				}
				continue
			}
			applyTransitionEvent(st, ev)
		}
		if sessErr != nil {
			remaining = append(remaining, sessEvents...)
			errs = append(errs, sessErr)
			continue
		}
		if sErr := t.saveStateLocked(ctx, sid, st); sErr != nil {
			remaining = append(remaining, sessEvents...)
			errs = append(errs, sErr)
			continue
		}
		t.deleteResponseProvenanceKeysLocked(ctx, consumed)
	}
	if rErr := t.rewriteSpoolLocked(remaining); rErr != nil {
		errs = append(errs, rErr)
	}
	return errors.Join(errs...)
}

func applyTransitionEvent(st *coordinationDeniedRecord, ev coordinationDeniedEvent) {
	switch ev.Kind {
	case transitionObserve:
		applyObserveOccurrence(st, CoordinationDeniedOccurrence{
			ID:        ev.OccurrenceID,
			RuleName:  ev.RuleName,
			RuleScope: ev.RuleScope,
			RuleKey:   ev.RuleKey,
		})
	case transitionAllow:
		st.ActiveRuleKey = ""
	case transitionAck:
		applyCommittedAck(st, ev.OccurrenceID, ev.RequestID, ev.ResponseID)
	}
}
