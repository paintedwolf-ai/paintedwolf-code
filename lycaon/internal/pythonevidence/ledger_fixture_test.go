package pythonevidence

import (
	"errors"
	"strings"
)

// AddImportedUnit records an imported or dynamic source unit on the execution.
func (l *ExecutionLedger) AddImportedUnit(unit SourceUnit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.exec.ImportedUnits = append(l.exec.ImportedUnits, unit)
}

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

func (l *ExecutionLedger) OverlayEvents() []LedgerOverlayEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]LedgerOverlayEvent(nil), l.overlayEvents...)
}

func (l *ExecutionLedger) OpenedDocuments() []DocumentOpenedFact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]DocumentOpenedFact(nil), l.openedDocuments...)
}

func (l *ExecutionLedger) DeliveredBytes() []BytesDeliveredFact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]BytesDeliveredFact(nil), l.deliveredBytes...)
}

func (l *ExecutionLedger) DerivedOutputs() []DerivedOutputFact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]DerivedOutputFact(nil), l.derivedOutputs...)
}
