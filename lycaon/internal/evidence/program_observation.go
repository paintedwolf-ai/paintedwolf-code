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
	// JoinedFiles may hold what was read beside other content.
	JoinedFiles []string
	// WrittenTrees are directories whose whole contents the read placed.
	WrittenTrees []string
	// AnyOutput says that the receiver was a program, which may have put what
	// it received in anything the operation wrote.
	AnyOutput bool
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
// path of stored content that an owner reads for what it writes.
func WithContentReadObserver(ctx context.Context, fn func(path string)) context.Context {
	return context.WithValue(ctx, contentReadObserverKey{}, fn)
}

// ReportContentRead notifies any observer attached to ctx.
func ReportContentRead(ctx context.Context, path string) {
	if fn, ok := ctx.Value(contentReadObserverKey{}).(func(string)); ok {
		fn(path)
	}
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
	return toolcontract.ProgramResultTool(tool) || toolcontract.IsRetiredJob(tool)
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
		content, result, ok := decodeProgramObservation(body)
		switch {
		case !ok:
		case !toolpresentation.CommandResultProjectsStreams(rec.SourceTool):
			output = append(output, content)
		case result != nil:
			stdout, stderr := result.Streams()
			output = append(output, stdout, stderr)
		}
	}
	return output
}

// decodeProgramObservation splits a stored program observation. result is nil
// when content is not the whole outcome of a program.
func decodeProgramObservation(stored string) (content string, result *toolpresentation.CommandResult, ok bool) {
	receipt, content, ok := parseProgramObservation(stored)
	if !ok {
		return "", nil, false
	}
	if decoded, _, whole := toolpresentation.DecodeCommandResult(content, &receipt); whole {
		result = &decoded
	}
	return content, result, true
}

// ProgramPublicationKey locates an unfinished publication.
type ProgramPublicationKey struct {
	SessionID string
	ProgramID string
	State     string
}

// ProgramProvenanceTarget binds the program's evidence and any shared chat custody.
type ProgramProvenanceTarget struct {
	SessionID     string
	ChatSessionID string
	ProjectDir    string
}

// AnnouncedUnpackFile records a file an archive extraction is about to write
// together with its pre-extraction disk identity so recovery only records
// origins for files that were actually created or replaced.
type AnnouncedUnpackFile struct {
	AbsPath            string   `json:"abs_path"`
	Path               string   `json:"path"`
	URLs               []string `json:"urls"`
	PreExists          bool     `json:"pre_exists,omitempty"`
	PreDevIno          string   `json:"pre_dev_ino,omitempty"`
	PreSize            int64    `json:"pre_size,omitempty"`
	PreModTimeUnixNano int64    `json:"pre_mod_time_unix_nano,omitempty"`
}

// ProgramHTTPProvenance describes external HTTP deliveries and file-custody writes
// observed during a command program run.
type ProgramHTTPProvenance struct {
	DirectWriteID    string `json:",omitempty"`
	ProgramID        string
	Tool             string `json:",omitempty"` // the tool that ran, when it is not command
	UntrustedContent bool
	ObservedURLs     []string // where the content in the output came from
	Origins          []FileOrigin
	AnnouncedFiles   []AnnouncedUnpackFile `json:",omitempty"`
	// Origin is the result that placed the custody, when no program did.
	Origin Origin `json:",omitzero"`
}

// WriteID identifies the journal for a command or a direct call.
func (p ProgramHTTPProvenance) WriteID() string {
	if p.ProgramID != "" {
		return p.ProgramID
	}
	return p.DirectWriteID
}

// FileOrigin records outside content even when its address is unknown.
type FileOrigin struct {
	Path string
	// Folder extends the origin to everything in the folder that has no nearer one.
	Folder bool
	// External marks content from outside the workspace even when no URL is named.
	External bool `json:",omitempty"`
	URLs     []string
	// ObservedCustodySeqs records the per-session custody sequence number last
	// observed when a local ("no outside origin") replacement was recorded, so
	// publication skips clearing any origin recorded later for the same path.
	ObservedCustodySeqs map[string]int `json:",omitempty"`
}

// IsExternal reports whether o records content from outside the workspace,
// with or without a named address.
func (o FileOrigin) IsExternal() bool {
	return o.External || len(o.URLs) > 0
}

// Content returns o's external content state.
func (o FileOrigin) Content() ExternalContent {
	return ExternalContent{Held: o.IsExternal(), URLs: slices.Clone(o.URLs)}
}

// BuildProgramProvenanceRecordsForSession constructs the ledger records of one
// command program for sessionID, stamping CoversUpTo on local ("no origin")
// records from ObservedCustodySeqs[sessionID] so readers never let them cover
// a concurrent newer origin record.
func BuildProgramProvenanceRecordsForSession(roots CitationRoots, sessionID string, prov ProgramHTTPProvenance) []Record {
	var recs []Record
	if prov.UntrustedContent || len(prov.ObservedURLs) > 0 {
		rec := programHTTPRecord(prov, prov.ObservedURLs)
		rec.UntrustedContent = prov.UntrustedContent
		recs = append(recs, rec)
	}
	shared := map[string]int{}
	for _, origin := range prov.Origins {
		id := custodyIdentity(roots, origin.Path)
		var covers *int
		coversKey := ""
		if sessionID != "" && origin.ObservedCustodySeqs != nil {
			if obsSeq, ok := origin.ObservedCustodySeqs[sessionID]; ok {
				v := obsSeq
				covers = &v
				coversKey = strconv.Itoa(obsSeq)
			}
		}
		isExternal := origin.External || len(origin.URLs) > 0
		// A record can hold one path of each name, so every root has its own.
		key := strconv.FormatBool(origin.Folder) + "\n" + strconv.FormatBool(isExternal) + "\n" + id.RootID + "\n" + coversKey + "\n" + strings.Join(origin.URLs, "\n")
		at, ok := shared[key]
		if !ok {
			rec := programLocalRecord(prov)
			if isExternal {
				rec = programHTTPRecord(prov, origin.URLs)
				rec.Custody.External = true
			}
			rec.Custody.Tree = origin.Folder
			rec.Custody.CoversUpTo = covers
			at = len(recs)
			shared[key] = at
			recs = append(recs, rec)
		}
		recs[at].touchIdentity(id, FidelityStructured)
	}
	return recs
}

func programHTTPRecord(prov ProgramHTTPProvenance, urls []string) Record {
	rec := Record{
		Kind:       "http_response",
		Shape:      ShapeSurfaceSnapshot,
		Fidelity:   FidelityStructured,
		Surface:    SurfaceHTTP,
		SourceTool: cmp.Or(prov.Tool, "command"),
	}
	for _, u := range urls {
		rec.touchURL(u)
	}
	captureProgramID(&rec, prov.ProgramID)
	return rec
}

// programLocalRecord replaces whatever origin its paths had with none.
func programLocalRecord(prov ProgramHTTPProvenance) Record {
	rec := Record{Kind: "write", Shape: ShapeStructuredEvent, Fidelity: FidelityStructured, SourceTool: cmp.Or(prov.Tool, "command")}
	captureProgramID(&rec, prov.ProgramID)
	return rec
}

func captureProgramID(rec *Record, programID string) {
	if id := strings.TrimSpace(programID); id != "" {
		captureRecordBody(rec, programIDField+id)
	}
}
