package commandprogram

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SubmittedSourceUnit names the source a program was submitted as. Commands of
// a sourced file or an evaluated string belong to another unit.
const SubmittedSourceUnit = "submitted"

// SourceIntegrityError identifies a capture that cannot supply one complete,
// authoritative syntax unit. It is not evidence of zero earlier parent effects.
type SourceIntegrityError struct{ SourceID string }

func (e *SourceIntegrityError) Error() string {
	return "captured source identity or byte digest is inconsistent"
}

// LoadSourceUnit captures through the source owner when the source statement is
// reached, verifies exact bytes, and validates the entire captured syntax unit.
// It performs no dispatch, aggregate settlement or replay of the parent program.
func LoadSourceUnit(ctx context.Context, capture SourceCapture, invocation toolcontract.OperationInvocation, path Field, memory commandsurface.ProgramMemoryAdmission) (*commandsurface.ParsedProgram, CapturedSource, error) {
	if invocation.Kind != toolcontract.ProgramChildInvocation {
		return nil, CapturedSource{}, fmt.Errorf("source unit requires a program-child invocation")
	}
	if err := invocation.Validate(); err != nil {
		return nil, CapturedSource{}, err
	}
	if capture == nil {
		return nil, CapturedSource{}, fmt.Errorf("source capture binding unavailable")
	}
	parser, err := commandsurface.NewProgramParser(ctx, memory)
	if err != nil {
		return nil, CapturedSource{}, err
	}
	defer func() { _ = parser.Close() }()
	maximum := commandsurface.SyntaxUnitByteLimit(true)
	releaseCapture, err := memory.ReserveProgramState(ctx, 2*maximum)
	if err != nil {
		return nil, CapturedSource{}, err
	}
	if releaseCapture == nil {
		return nil, CapturedSource{}, fmt.Errorf("source capture admission returned no release")
	}
	// This covers the producer buffer and clone until the parsed state lease exists.
	defer releaseCapture()
	source, err := capture.Capture(ctx, invocation, SourceCaptureRequest{Path: path, MaximumBytes: maximum, Representation: toolcontract.UTF8SourceBytes})
	if err != nil {
		return nil, CapturedSource{}, err
	}
	if int64(len(source.Bytes)) > maximum {
		return nil, CapturedSource{Pin: source.Pin}, &commandsurface.SyntaxDiagnostic{Code: policycode.CommandLimitExceeded, Span: toolcontract.SourceSpan{Line: 1, Column: 1}, Expected: "bounded captured source bytes", Limit: "source_bytes", Unit: "bytes", Maximum: maximum, Observed: int64(len(source.Bytes))}
	}
	source.Bytes = bytes.Clone(source.Bytes)
	pin := source.Pin
	if pin.Representation != toolcontract.UTF8SourceBytes {
		return nil, CapturedSource{Pin: source.Pin}, &commandsurface.SyntaxDiagnostic{Code: policycode.CommandOperandInvalid, Span: toolcontract.SourceSpan{Line: 1, Column: 1}, Expected: "source scripts captured as UTF-8 without BOM"}
	}
	sum := sha256.Sum256(source.Bytes)
	if pin.SourceID == "" || pin.Revision == "" || pin.StartByte != 0 || pin.EndByte != int64(len(source.Bytes)) || pin.SHA256 != hex.EncodeToString(sum[:]) {
		return nil, CapturedSource{}, &SourceIntegrityError{SourceID: pin.SourceID}
	}
	parsed, err := parser.Parse(source.Bytes, commandsurface.ParseOptions{SourceName: pin.SourceID, Sourced: true, Version: toolcontract.LanguageVersion, CatalogDigest: invocation.CatalogDigest})
	if err != nil {
		return nil, CapturedSource{Pin: source.Pin}, err
	}
	return parsed, source, nil
}
