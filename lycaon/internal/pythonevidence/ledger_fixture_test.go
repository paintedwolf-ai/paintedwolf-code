package pythonevidence

import (
	"errors"
	"strings"
)

// RecordNativeSourceRange records a revision-bound native source range delivered
// to the model (fact #5). Only this fact can ground model source citations.
func (l *ExecutionLedger) RecordNativeSourceRange(fact NativeSourceRangeFact) error {
	if strings.TrimSpace(fact.HostHandle) == "" {
		return errors.New("native source range requires host_handle")
	}
	if !fact.Revision.HasIdentity() {
		return errors.New("native source range requires revision identity")
	}
	if fact.StartLine <= 0 || fact.EndLine < fact.StartLine {
		return errors.New("native source range requires valid 1-based line range")
	}
	if fact.DeliveredAt.IsZero() {
		fact.DeliveredAt = l.now().UTC()
	}
	if fact.ExecutionID == "" {
		fact.ExecutionID = l.exec.ExecutionID
	}
	l.mu.Lock()
	l.nativeSourceRanges = append(l.nativeSourceRanges, fact)
	l.mu.Unlock()
	return nil
}

func (l *ExecutionLedger) DeliveredBytes() []BytesDeliveredFact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]BytesDeliveredFact(nil), l.deliveredBytes...)
}
