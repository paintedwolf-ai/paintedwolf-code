package evidence

import (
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

type contentReadObserverKey struct{}

// WithContentReadObserver attaches a callback to ctx that receives the absolute
// path of stored content that an owner reads for its streams.
func WithContentReadObserver(ctx context.Context, fn func(path string)) context.Context {
	return context.WithValue(ctx, contentReadObserverKey{}, fn)
}

// ReportContentRead notifies any observer attached to ctx.
func ReportContentRead(ctx context.Context, path string) {
	if fn, ok := ctx.Value(contentReadObserverKey{}).(func(string)); ok {
		fn(path)
	}
}

// FileOriginFollower carries the origins of files to what an operation makes
// of them. The operation asks before its first effect, and starts only when the
// origins it needs could be read. When it has ended, also with an error, it
// calls the returned function with what it made. All paths are absolute.
type FileOriginFollower interface {
	BeginTransfer(FileTransfer) (func(done ...FileTransfer), error)
	BeginDerivation(FileDerivation) (func(made ...DerivedFile), error)
}

// FileTransfer puts the file or folder From at To, or removes it when To is
// empty. One for a folder stands for everything in it.
type FileTransfer struct {
	From, To string
}

// FileDerivation makes files from the content of Sources. Without Rewrites,
// that content joins what the files hold.
type FileDerivation struct {
	Sources  []string
	Rewrites bool
}

// DerivedFile is a file, or a new folder that stands for everything in it.
type DerivedFile struct {
	Path   string
	Folder bool
}

type fileOriginFollowerKey struct{}

// WithFileOriginFollower attaches the follower to ctx.
func WithFileOriginFollower(ctx context.Context, follower FileOriginFollower) context.Context {
	return context.WithValue(ctx, fileOriginFollowerKey{}, follower)
}

// BeginFileTransfer asks the follower attached to ctx, if there is one.
func BeginFileTransfer(ctx context.Context, transfer FileTransfer) (func(done ...FileTransfer), error) {
	if follower, ok := ctx.Value(fileOriginFollowerKey{}).(FileOriginFollower); ok {
		return follower.BeginTransfer(transfer)
	}
	return func(...FileTransfer) {}, nil
}

// BeginFileDerivation asks the follower attached to ctx, if there is one.
func BeginFileDerivation(ctx context.Context, derivation FileDerivation) (func(made ...DerivedFile), error) {
	if follower, ok := ctx.Value(fileOriginFollowerKey{}).(FileOriginFollower); ok {
		return follower.BeginDerivation(derivation)
	}
	return func(...DerivedFile) {}, nil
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
	return toolcontract.ProgramResultTool(tool)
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
	ProgramID        string
	UntrustedContent bool
	ObservedURLs     []string // where the content in the output came from
	Origins          []FileOrigin
}

// FileOrigin states where the content at Path came from: the addresses in URLs,
// or nowhere outside when that list is empty.
type FileOrigin struct {
	Path string
	// Folder extends the origin to everything in the folder that has no nearer one.
	Folder bool
	URLs   []string
}

// BuildProgramProvenanceRecords constructs the ledger records of one command
// program: what its output received from outside, and one record for all files,
// or all folders, that share an origin.
func BuildProgramProvenanceRecords(roots CitationRoots, prov ProgramHTTPProvenance) []Record {
	var recs []Record
	if prov.UntrustedContent || len(prov.ObservedURLs) > 0 {
		rec := programHTTPRecord(prov.ProgramID, prov.ObservedURLs)
		rec.UntrustedContent = prov.UntrustedContent
		recs = append(recs, rec)
	}
	shared := map[string]int{}
	for _, origin := range prov.Origins {
		key := strconv.FormatBool(origin.Folder) + "\n" + strings.Join(origin.URLs, "\n")
		at, ok := shared[key]
		if !ok {
			rec := programLocalRecord(prov.ProgramID)
			if len(origin.URLs) > 0 {
				rec = programHTTPRecord(prov.ProgramID, origin.URLs)
				rec.Custody.External = true
			}
			rec.Custody.Tree = origin.Folder
			at = len(recs)
			shared[key] = at
			recs = append(recs, rec)
		}
		addRecordPath(roots, &recs[at], origin.Path, FidelityStructured)
	}
	return recs
}

func programHTTPRecord(programID string, urls []string) Record {
	rec := Record{
		Kind:       "http_response",
		Shape:      ShapeSurfaceSnapshot,
		Fidelity:   FidelityStructured,
		Surface:    SurfaceHTTP,
		SourceTool: "command",
	}
	for _, u := range urls {
		rec.touchURL(u)
	}
	captureProgramID(&rec, programID)
	return rec
}

// programLocalRecord replaces whatever origin its paths had with none.
func programLocalRecord(programID string) Record {
	rec := Record{Kind: "write", Shape: ShapeStructuredEvent, Fidelity: FidelityStructured, SourceTool: "command"}
	captureProgramID(&rec, programID)
	return rec
}

func captureProgramID(rec *Record, programID string) {
	if id := strings.TrimSpace(programID); id != "" {
		captureRecordBody(rec, programIDField+id)
	}
}
