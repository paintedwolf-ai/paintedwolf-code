package evidence

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"

	"github.com/lycaon/lycaon/pkg/api"
)

// ExchangeProvenance summarizes the external provenance of one completed
// network read: an HTTP exchange, or a Git transfer.
type ExchangeProvenance struct {
	External     bool
	ObservedURLs []string
	WroteStdout  bool
	WroteStderr  bool
	WrittenFiles []string
	// WrittenTrees are directories whose whole contents the read placed.
	WrittenTrees []string
	// Page is the remote HTML document the read wrote to its stdout.
	Page *DeliveredPage
}

// DeliveredPage is a remote HTML document an exchange delivered.
type DeliveredPage struct {
	Host        string
	Bytes       int64
	ContentType string
}

type exchangeProvenanceObserverKey struct{}

// WithExchangeProvenanceObserver attaches a callback to ctx that receives provenance
// for each HTTP exchange performed within that context.
func WithExchangeProvenanceObserver(ctx context.Context, fn func(ExchangeProvenance)) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	prev, _ := ctx.Value(exchangeProvenanceObserverKey{}).(func(ExchangeProvenance))
	if prev != nil {
		combined := func(p ExchangeProvenance) {
			prev(p)
			fn(p)
		}
		return context.WithValue(ctx, exchangeProvenanceObserverKey{}, combined)
	}
	return context.WithValue(ctx, exchangeProvenanceObserverKey{}, fn)
}

// ContentFlow is stored content an operation delivered: Source is what it
// read, and Files, when set, now hold content derived from it. Files without a
// Source hold content derived from anything the operation read.
type ContentFlow struct {
	Source string
	Files  []string
}

type contentFlowObserverKey struct{}

// WithContentFlowObserver attaches a callback to ctx that receives each
// content flow reported within that context.
func WithContentFlowObserver(ctx context.Context, fn func(ContentFlow)) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, contentFlowObserverKey{}, fn)
}

// ReportContentFlow notifies any observer attached to ctx.
func ReportContentFlow(ctx context.Context, flow ContentFlow) {
	if ctx == nil || (flow.Source == "" && len(flow.Files) == 0) {
		return
	}
	if fn, ok := ctx.Value(contentFlowObserverKey{}).(func(ContentFlow)); ok && fn != nil {
		fn(flow)
	}
}

// FileTransfer puts the file or folder From at To, or removes it when To is
// empty. Both paths are absolute.
type FileTransfer struct {
	From, To string
}

type fileTransferObserverKey struct{}

// WithFileTransferObserver attaches the reader of file origins to ctx.
func WithFileTransferObserver(ctx context.Context, begin func(FileTransfer) (func(done ...FileTransfer), error)) context.Context {
	return context.WithValue(ctx, fileTransferObserverKey{}, begin)
}

// BeginFileTransfer reads the origin of every file that a transfer concerns.
// The operation may start only when that succeeds. When it has ended, also with
// an error, it calls the returned function with the transfers it made. One for
// a folder stands for everything in it.
func BeginFileTransfer(ctx context.Context, transfer FileTransfer) (func(done ...FileTransfer), error) {
	if begin, ok := ctx.Value(fileTransferObserverKey{}).(func(FileTransfer) (func(done ...FileTransfer), error)); ok {
		return begin(transfer)
	}
	return func(...FileTransfer) {}, nil
}

// ReportExchangeProvenance notifies any observer attached to ctx.
func ReportExchangeProvenance(ctx context.Context, p ExchangeProvenance) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(exchangeProvenanceObserverKey{}).(func(ExchangeProvenance)); ok && fn != nil {
		fn(p)
	}
}

// BuildProgramObservation captures execution output without inferring source access.
func BuildProgramObservation(tool string, receipt *api.CommandProgramReceipt, content string) Record {
	if receipt == nil || strings.TrimSpace(receipt.ID) == "" || strings.TrimSpace(receipt.ParentReceiptID) == "" {
		return Record{}
	}
	if !isProgramObservationTool(tool) {
		return Record{}
	}
	rec := Record{Kind: "command", Shape: ShapeCommand, SourceTool: tool, Fidelity: FidelityOpaque}
	captureRecordBody(&rec, formatProgramObservation(receipt, content))
	return rec
}

const (
	programIDMarker      = "program_id:"
	programIDField       = programIDMarker + " "
	programStateField    = "state: "
	programStatusField   = "status_code: "
	programBodySeparator = "\n\n"
)

func isProgramObservationTool(tool string) bool {
	if family, ok := toolcontract.FamilyOf(tool); ok && family == toolcontract.FamilyCommandJob {
		return true
	}
	return toolcontract.ProgramResultProvenanceTool(tool)
}

func formatProgramObservation(receipt *api.CommandProgramReceipt, content string) string {
	header := programIDField + receipt.ID + "\n" + programStateField + string(receipt.State)
	if receipt.StatusCode != nil {
		header += "\n" + programStatusField + strconv.Itoa(*receipt.StatusCode)
	}
	return header + programBodySeparator + content
}

func parseProgramObservation(stored string) (api.CommandProgramReceipt, string, bool) {
	header, content, _ := strings.Cut(stored, programBodySeparator)
	idLine, fields, ok := strings.Cut(header, "\n")
	id, idOK := strings.CutPrefix(idLine, programIDField)
	if !ok || !idOK || strings.TrimSpace(id) == "" {
		return api.CommandProgramReceipt{}, "", false
	}
	stateLine, statusLine, hasStatus := strings.Cut(fields, "\n")
	state, ok := strings.CutPrefix(stateLine, programStateField)
	if !ok || !slices.Contains(api.AllCommandProgramStateValues(), api.CommandProgramState(state)) {
		return api.CommandProgramReceipt{}, "", false
	}
	receipt := api.CommandProgramReceipt{ID: id, State: api.CommandProgramState(state)}
	if hasStatus {
		status, ok := strings.CutPrefix(statusLine, programStatusField)
		exit, err := strconv.Atoi(status)
		if !ok || err != nil {
			return api.CommandProgramReceipt{}, "", false
		}
		receipt.StatusCode = &exit
	}
	return receipt, content, true
}

// programObservationExcerptBodies reads only the output shown by the provider.
func programObservationExcerptBodies(rec Record) []string {
	var output []string
	for _, body := range rec.Body {
		if !strings.HasPrefix(body, programIDMarker) {
			output = append(output, body)
			continue
		}
		receipt, content, ok := parseProgramObservation(body)
		if !ok {
			continue
		}
		if !toolpresentation.CommandResultProjectsStreams(rec.SourceTool) {
			output = append(output, content)
			continue
		}
		if result, _, ok := toolpresentation.DecodeCommandResult(content, &receipt); ok {
			stdout, stderr := result.Streams()
			output = append(output, stdout, stderr)
		}
	}
	return output
}

// CustodyLookup returns the outside addresses a file came from.
type CustodyLookup func(path string) []string

// ProgramPublicationKey locates an unfinished publication.
type ProgramPublicationKey struct {
	SessionID string
	ProgramID string
}

// ProgramProvenanceTarget binds the program's evidence and any shared chat custody.
type ProgramProvenanceTarget struct {
	SessionID     string
	ChatSessionID string
	ProjectDir    string
}

// ProgramHTTPProvenance describes external HTTP deliveries and file-custody writes
// observed during a command program run.
type ProgramHTTPProvenance struct {
	// SourceTool is the tool the record is about; empty means a command program.
	SourceTool       string `json:",omitempty"`
	ProgramID        string
	UntrustedContent bool
	ObservedURLs     []string
	CustodyPaths     []string
	CustodyTrees     []string
	ClearedPaths     []string
}

// BuildProgramHTTPRecord constructs an http_response ledger record for a command
// program that observed external HTTP traffic or wrote external custody files.
func BuildProgramHTTPRecord(roots CitationRoots, prov ProgramHTTPProvenance) Record {
	if !prov.UntrustedContent && len(prov.ObservedURLs) == 0 && len(prov.CustodyPaths) == 0 {
		return Record{}
	}
	rec := Record{
		Kind:             "http_response",
		Shape:            ShapeSurfaceSnapshot,
		Fidelity:         FidelityStructured,
		Surface:          SurfaceHTTP,
		SourceTool:       cmp.Or(prov.SourceTool, "command"),
		UntrustedContent: prov.UntrustedContent,
		Custody:          FileCustody{External: len(prov.CustodyPaths) > 0},
	}
	for _, u := range prov.ObservedURLs {
		rec.touchURL(u)
	}
	for _, p := range prov.CustodyPaths {
		addRecordPath(roots, &rec, p, FidelityStructured)
	}
	if strings.TrimSpace(prov.ProgramID) != "" {
		captureRecordBody(&rec, "program_id: "+strings.TrimSpace(prov.ProgramID))
	}
	return rec
}

// BuildProgramTreeRecord constructs the custody record for directories a
// command program filled from the network, such as a clone.
func BuildProgramTreeRecord(roots CitationRoots, prov ProgramHTTPProvenance) Record {
	if len(prov.CustodyTrees) == 0 {
		return Record{}
	}
	rec := Record{
		Kind:       "http_response",
		Shape:      ShapeSurfaceSnapshot,
		Fidelity:   FidelityStructured,
		Surface:    SurfaceHTTP,
		SourceTool: "command",
		Custody:    FileCustody{External: true, Tree: true},
	}
	for _, u := range prov.ObservedURLs {
		rec.touchURL(u)
	}
	for _, p := range prov.CustodyTrees {
		addRecordPath(roots, &rec, p, FidelityStructured)
	}
	if strings.TrimSpace(prov.ProgramID) != "" {
		captureRecordBody(&rec, "program_id: "+strings.TrimSpace(prov.ProgramID))
	}
	return rec
}

// BuildProgramCustodyReplacementRecord constructs a whole-file local write record
// when a command program overwrites or removes paths that previously held external custody.
func BuildProgramCustodyReplacementRecord(roots CitationRoots, prov ProgramHTTPProvenance) Record {
	if len(prov.ClearedPaths) == 0 {
		return Record{}
	}
	rec := Record{
		Kind:       "write",
		Shape:      ShapeStructuredEvent,
		Fidelity:   FidelityStructured,
		SourceTool: "command",
	}
	for _, p := range prov.ClearedPaths {
		addRecordPath(roots, &rec, p, FidelityStructured)
	}
	if strings.TrimSpace(prov.ProgramID) != "" {
		captureRecordBody(&rec, "program_id: "+strings.TrimSpace(prov.ProgramID))
	}
	return rec
}
