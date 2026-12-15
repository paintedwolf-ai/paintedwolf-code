package recall

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/contentblob"
	"github.com/lycaon/lycaon/internal/search"
)

const (
	// WindowMaxLines is the maximum number of lines returned in one evidence window page.
	WindowMaxLines = 80
	// WindowMaxBytes is the maximum serialized content bytes per evidence window page.
	WindowMaxBytes = 16 * 1024
	// WindowMaxTerms bounds literal search terms per window request.
	WindowMaxTerms = 8
	// WindowMaxTermsBytes bounds combined UTF-8 byte length across all window search terms.
	WindowMaxTermsBytes = 256
	// WindowMaxContext bounds surrounding context lines around each matching line.
	WindowMaxContext = 5
)

// WindowStatus classifies the state of the underlying evidence body for a window call.
type WindowStatus string

const (
	WindowStatusOK      WindowStatus = "ok"
	WindowStatusChanged WindowStatus = "changed"
	WindowStatusDeleted WindowStatus = "deleted"
	WindowStatusExpired WindowStatus = "expired"
)

// ErrWindowInvalid reports an invalid evidence window parameter or target.
type ErrWindowInvalid struct {
	Field  string
	Reason string
}

func (e *ErrWindowInvalid) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("recall window %s: %s", e.Field, e.Reason)
	}
	return "recall window: " + e.Reason
}

// WindowRequest pages or searches physical lines of a single authorized evidence record.
type WindowRequest struct {
	StartLine  *int     `json:"start_line,omitempty"`
	EndLine    *int     `json:"end_line,omitempty"`
	Terms      []string `json:"terms,omitempty"`
	Context    int      `json:"context,omitempty"`
	StartRune  int      `json:"start_rune,omitempty"`
	BodyDigest string   `json:"body_digest,omitempty"`
}

// WindowContinuation is a complete callable recall request for the next window page.
type WindowContinuation struct {
	Query  string        `json:"query"`
	Widen  Widen         `json:"widen,omitempty"`
	Window WindowRequest `json:"window"`
}

// WindowLine is one numbered physical line (or UTF-8 rune slice of a long line).
type WindowLine struct {
	Line      int    `json:"line"`
	Text      string `json:"text"`
	Match     bool   `json:"match,omitempty"`
	StartRune int    `json:"start_rune,omitempty"`
	EndRune   int    `json:"end_rune,omitempty"`
	Partial   bool   `json:"partial,omitempty"`
}

// WindowSegment is a contiguous run of numbered lines.
type WindowSegment struct {
	StartLine int          `json:"start_line"`
	EndLine   int          `json:"end_line"`
	Lines     []WindowLine `json:"lines"`
}

// WindowPage is the paged result of an evidence window query.
type WindowPage struct {
	Status             WindowStatus        `json:"status"`
	SessionID          string              `json:"session_id,omitempty"`
	Handle             string              `json:"handle,omitempty"`
	BodyDigest         string              `json:"body_digest,omitempty"`
	TotalLines         int                 `json:"total_lines"`
	CaptureComplete    bool                `json:"capture_complete"`
	CaptureStatus      string              `json:"capture_status"`
	HitsInPage         int                 `json:"hits_in_page,omitempty"`
	TotalMatchingLines int                 `json:"total_matching_lines,omitempty"`
	Segments           []WindowSegment     `json:"segments"`
	NextRequest        *WindowContinuation `json:"next_request,omitempty"`
}

var emptyBodyDigest = func() string {
	sum := sha256.Sum256([]byte("[]"))
	return hex.EncodeToString(sum[:])
}()

// ValidateWindowRequest validates window selector arguments before execution.
func ValidateWindowRequest(req Request) error {
	w := req.Window
	if w == nil {
		return nil
	}
	if req.History != nil {
		return &ErrWindowInvalid{Field: "window", Reason: "window cannot be combined with history"}
	}
	if req.Record != nil {
		return &ErrWindowInvalid{Field: "window", Reason: "window cannot be combined with record"}
	}
	if strings.TrimSpace(req.Query) == "" {
		return &ErrWindowInvalid{Field: "window", Reason: "window requires an evidence query"}
	}
	if w.StartLine != nil && *w.StartLine <= 0 {
		return &ErrWindowInvalid{Field: "window.start_line", Reason: "start_line must be >= 1"}
	}
	if w.EndLine != nil && *w.EndLine <= 0 {
		return &ErrWindowInvalid{Field: "window.end_line", Reason: "end_line must be >= 1"}
	}
	if w.StartLine != nil && w.EndLine != nil && *w.EndLine < *w.StartLine {
		return &ErrWindowInvalid{Field: "window.end_line", Reason: "end_line must be >= start_line"}
	}
	if len(w.Terms) > WindowMaxTerms {
		return &ErrWindowInvalid{Field: "window.terms", Reason: fmt.Sprintf("at most %d terms are allowed", WindowMaxTerms)}
	}
	totalTermBytes := 0
	for _, term := range w.Terms {
		if term == "" {
			return &ErrWindowInvalid{Field: "window.terms", Reason: "terms must be nonempty literal strings"}
		}
		totalTermBytes += len(term)
	}
	if totalTermBytes > WindowMaxTermsBytes {
		return &ErrWindowInvalid{Field: "window.terms", Reason: fmt.Sprintf("combined terms length %d exceeds %d UTF-8 bytes", totalTermBytes, WindowMaxTermsBytes)}
	}
	if w.Context < 0 || w.Context > WindowMaxContext {
		return &ErrWindowInvalid{Field: "window.context", Reason: fmt.Sprintf("context must be between 0 and %d", WindowMaxContext)}
	}
	if w.StartRune < 0 {
		return &ErrWindowInvalid{Field: "window.start_rune", Reason: "start_rune must be >= 0"}
	}
	if w.StartRune > 0 && strings.TrimSpace(w.BodyDigest) == "" {
		return &ErrWindowInvalid{Field: "window.start_rune", Reason: "nonzero start_rune requires body_digest"}
	}
	return nil
}

// SplitPhysicalLines splits multipart evidence body parts into physical 1-based lines.
// Parts lacking a trailing newline receive an explicit newline separator before the
// next part; interior blank lines are preserved; a terminal newline adds no phantom
// line; an empty body produces zero lines.
func SplitPhysicalLines(parts []string) []string {
	if len(parts) == 0 {
		return []string{}
	}
	var buf strings.Builder
	separator := false
	for _, part := range parts {
		if separator {
			buf.WriteByte('\n')
		}
		buf.WriteString(part)
		separator = !strings.HasSuffix(part, "\n")
	}
	if buf.Len() == 0 {
		return []string{}
	}
	joined := strings.TrimSuffix(buf.String(), "\n")
	return strings.Split(joined, "\n")
}

type windowTarget struct {
	sessionID string
	handle    string
}

func resolveSingleWindowTarget(hits []search.Hit) (windowTarget, bool, error) {
	seen := make(map[string]windowTarget)
	for _, h := range hits {
		session := strings.TrimSpace(h.SessionID)
		handle := strings.TrimSpace(h.Handle)
		if session == "" || handle == "" {
			continue
		}
		key := session + "\x00" + handle
		seen[key] = windowTarget{sessionID: session, handle: handle}
	}
	if len(seen) == 0 {
		if len(hits) > 0 {
			return windowTarget{}, false, &ErrWindowInvalid{
				Field:  "query",
				Reason: "window requires a query resolving to one authorized (session, handle) pair",
			}
		}
		return windowTarget{}, false, nil
	}
	if len(seen) > 1 {
		return windowTarget{}, false, &ErrWindowInvalid{
			Field:  "query",
			Reason: fmt.Sprintf("window requires one authorized (session, handle) pair, matched %d", len(seen)),
		}
	}
	for _, t := range seen {
		return t, true, nil
	}
	return windowTarget{}, false, nil
}

func (s *Service) executeWindow(ctx context.Context, req Request, scope Scope, out *Result, live []search.Hit, removed int) (*Result, error) {
	target, found, err := resolveSingleWindowTarget(live)
	if err != nil {
		return nil, err
	}
	if !found {
		if removed > 0 || strings.TrimSpace(req.Window.BodyDigest) != "" {
			out.Resolution = ResolutionRecordDeleted
			out.Count = Count{Value: 0, Relation: RelationExact}
			out.Window = &WindowPage{
				Status:        WindowStatusDeleted,
				CaptureStatus: "unavailable",
				Segments:      []WindowSegment{},
			}
			out.NextAction = "That evidence record was deleted; its bytes are no longer available."
			out.Receipt = receiptFor(req, scope, 0, 0, false)
			return out, nil
		}
		return s.emptyResult(ctx, req, scope, out, removed)
	}

	var projectID, sha string
	var truncatedFlag int
	err = s.db.QueryRowContext(ctx,
		`SELECT project_id, content_blob_sha256, truncated FROM evidence_records WHERE session_id = ? AND handle = ?`,
		target.sessionID, target.handle).Scan(&projectID, &sha, &truncatedFlag)
	if errors.Is(err, sql.ErrNoRows) {
		status := WindowStatusExpired
		resolution := ResolutionExecutorDegraded
		if strings.TrimSpace(req.Window.BodyDigest) != "" {
			status = WindowStatusDeleted
			resolution = ResolutionRecordDeleted
		}
		out.Resolution = resolution
		out.Count = Count{Value: 0, Relation: RelationExact}
		out.Window = &WindowPage{
			Status:        status,
			SessionID:     target.sessionID,
			Handle:        target.handle,
			CaptureStatus: "unavailable",
			Segments:      []WindowSegment{},
		}
		out.Receipt = receiptFor(req, scope, 0, 0, false)
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("recall window: load evidence record: %w", err)
	}

	captureComplete := truncatedFlag == 0
	captureStatus := "complete"
	if !captureComplete {
		captureStatus = "truncated"
	}

	var parts []string
	bodyDigest := emptyBodyDigest
	if sha != "" {
		raw, readErr := contentblob.Read(contentblob.StoreFor(s.dataDir, projectID), sha)
		if readErr != nil {
			out.Resolution = ResolutionExecutorDegraded
			out.Issues = append(out.Issues, fmt.Sprintf("%s: read recorded body: %v", target.handle, readErr))
			out.Count = Count{Value: 0, Relation: RelationExact}
			out.Window = &WindowPage{
				Status:          WindowStatusExpired,
				SessionID:       target.sessionID,
				Handle:          target.handle,
				BodyDigest:      sha,
				CaptureComplete: captureComplete,
				CaptureStatus:   "unavailable",
				Segments:        []WindowSegment{},
			}
			out.NextAction = "Stored body bytes for this evidence handle are missing or expired."
			out.Receipt = receiptFor(req, scope, 0, 0, false)
			return out, nil
		}
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, fmt.Errorf("recall window: decode recorded body: %w", err)
		}
		bodyDigest = sha
	}

	if wantDigest := strings.TrimSpace(req.Window.BodyDigest); wantDigest != "" && wantDigest != bodyDigest {
		out.Resolution = ResolutionMatched
		out.Count = Count{Value: 0, Relation: RelationExact}
		out.Window = &WindowPage{
			Status:          WindowStatusChanged,
			SessionID:       target.sessionID,
			Handle:          target.handle,
			BodyDigest:      bodyDigest,
			TotalLines:      len(SplitPhysicalLines(parts)),
			CaptureComplete: captureComplete,
			CaptureStatus:   captureStatus,
			Segments:        []WindowSegment{},
		}
		out.NextAction = "The stored body digest changed since the prior page. Re-read from line 1 without the stale digest."
		out.Receipt = receiptFor(req, scope, 0, 0, false)
		return out, nil
	}

	lines := SplitPhysicalLines(parts)
	page, err := buildWindowPage(lines, target, bodyDigest, captureComplete, captureStatus, req)
	if err != nil {
		return nil, err
	}

	// Decorate hit metadata (preserving record_request/currency) without inlining duplicate body.
	hits, bodyIssues := s.decorateWithoutBodies(ctx, req.Caller, scope, live)
	out.Hits = hits
	out.Resolution = ResolutionMatched
	if len(bodyIssues) > 0 {
		out.Issues = append(out.Issues, bodyIssues...)
	}
	out.setWindow(req, scope, page, len(hits))
	return out, nil
}

func (out *Result) setWindow(req Request, scope Scope, page *WindowPage, hitCount int) {
	out.Window = page
	out.Truncated = page.NextRequest != nil
	emittedLines := 0
	emittedBytes := 0
	for _, seg := range page.Segments {
		emittedLines += len(seg.Lines)
		for _, ln := range seg.Lines {
			emittedBytes += len(ln.Text)
		}
	}
	out.Count = Count{Value: emittedLines, Relation: relationFor(out.Truncated)}
	out.Receipt = receiptFor(req, scope, hitCount, emittedBytes, out.Truncated)
}

func (s *Service) decorateWithoutBodies(ctx context.Context, caller Caller, scope Scope, hits []search.Hit) ([]Hit, []string) {
	out := make([]Hit, 0, len(hits))
	var issues []string
	for _, h := range hits {
		out = append(out, Hit{
			Handle:    h.Handle,
			HitID:     h.ID,
			Kind:      firstNonEmpty(h.Kind, h.HitKind),
			Tool:      strings.TrimSpace(h.Tool),
			SessionID: h.SessionID,
			Worker:    strings.TrimSpace(h.WorkerName),
			AgentType: h.AgentType,
			LegID:     h.LegID,
			Mine:      strings.TrimSpace(h.SessionID) == strings.TrimSpace(caller.SessionID),
			TS:        h.TS,
			Path:      cleanRecallPath(h.Path),
			Line:      h.Line,
			URL:       h.URL,
			Snippet:   clampChars(h.Snippet, SnippetMaxChars),
			Untrusted: h.Untrusted,
			Trust:     h.Trust,
			Verified:  h.Verified,
			Currency:  CurrencyUnknown,
		})
		record, err := s.recordCoordinates(ctx, h)
		if err != nil {
			issues = append(issues, fmt.Sprintf("%s: load canonical coordinates: %v", h.MessageID, err))
		} else if record != nil {
			out[len(out)-1].sourceMessageID = record.request.MessageID
			if h.SessionID == caller.SessionID {
				out[len(out)-1].Record = record.request
			}
			out[len(out)-1].TS = record.observedAt
		}
	}
	s.enrichFromEvidenceRecords(ctx, out)
	s.attachSourceContexts(ctx, hits, out)
	s.attachCurrency(ctx, scope, out)
	return out, issues
}

type lineInterval struct {
	start int // 1-based inclusive
	end   int // 1-based inclusive
}

func buildWindowPage(lines []string, target windowTarget, bodyDigest string, captureComplete bool, captureStatus string, req Request) (*WindowPage, error) {
	w := req.Window
	totalLines := len(lines)
	page := &WindowPage{
		Status:          WindowStatusOK,
		SessionID:       target.sessionID,
		Handle:          target.handle,
		BodyDigest:      bodyDigest,
		TotalLines:      totalLines,
		CaptureComplete: captureComplete,
		CaptureStatus:   captureStatus,
		Segments:        []WindowSegment{},
	}

	startLine := 1
	if w.StartLine != nil {
		startLine = *w.StartLine
	}
	endLine := totalLines
	if w.EndLine != nil {
		endLine = *w.EndLine
	}
	if totalLines == 0 || startLine > totalLines {
		if w.StartRune > 0 {
			return nil, &ErrWindowInvalid{Field: "window.start_rune", Reason: "start_rune is out of range for empty window"}
		}
		return page, nil
	}
	if endLine > totalLines {
		endLine = totalLines
	}

	// Validate start_rune against the starting line when continuing a split line.
	if w.StartRune > 0 {
		startingLineRunes := utf8.RuneCountInString(lines[startLine-1])
		if w.StartRune >= startingLineRunes {
			return nil, &ErrWindowInvalid{
				Field:  "window.start_rune",
				Reason: fmt.Sprintf("start_rune %d is outside line %d length %d", w.StartRune, startLine, startingLineRunes),
			}
		}
	}

	var intervals []lineInterval
	matchSet := make(map[int]bool)

	if len(w.Terms) == 0 {
		intervals = []lineInterval{{start: startLine, end: endLine}}
	} else {
		// On continuations (body_digest set), allow trailing context from a match up
		// to w.Context lines before startLine so page breaks inside trailing context
		// never lose context lines.
		scanStart := startLine
		if strings.TrimSpace(w.BodyDigest) != "" && w.Context > 0 {
			scanStart = max(1, startLine-w.Context)
		}
		for ln := scanStart; ln <= endLine; ln++ {
			if lineMatchesAllTerms(lines[ln-1], w.Terms) {
				if ln >= startLine {
					matchSet[ln] = true
				}
				lo := max(startLine, ln-w.Context)
				hi := min(endLine, ln+w.Context)
				if lo <= hi {
					intervals = appendMergedInterval(intervals, lineInterval{start: lo, end: hi})
				}
			}
		}
		page.TotalMatchingLines = len(matchSet)
	}

	if len(intervals) == 0 {
		return page, nil
	}

	segments, hitsInPage, nextLine, nextRune, hasMore := emitWindowSegments(lines, intervals, matchSet, startLine, w.StartRune)
	page.Segments = segments
	page.HitsInPage = hitsInPage

	if hasMore {
		nextStart := nextLine
		var nextEnd *int
		if w.EndLine != nil {
			endCopy := *w.EndLine
			nextEnd = &endCopy
		}
		nextWin := WindowRequest{
			StartLine:  &nextStart,
			EndLine:    nextEnd,
			Terms:      w.Terms,
			Context:    w.Context,
			StartRune:  nextRune,
			BodyDigest: bodyDigest,
		}
		page.NextRequest = &WindowContinuation{
			Query:  req.Query,
			Widen:  req.Widen,
			Window: nextWin,
		}
	}

	return page, nil
}

func emitWindowSegments(
	lines []string,
	intervals []lineInterval,
	matchSet map[int]bool,
	startLine, startRune int,
) (segments []WindowSegment, hitsInPage, nextLine, nextRune int, hasMore bool) {
	linesEmitted := 0
	bytesEmitted := 0
	firstLine := true

	for _, iv := range intervals {
		var segLines []WindowLine
		for ln := iv.start; ln <= iv.end; ln++ {
			if linesEmitted >= WindowMaxLines {
				nextLine = ln
				nextRune = 0
				hasMore = true
				break
			}

			runeOffset := 0
			if firstLine && ln == startLine && startRune > 0 {
				runeOffset = startRune
			}
			firstLine = false

			rawLine := lines[ln-1]
			isMatch := matchSet[ln]
			remainingBytes := WindowMaxBytes - bytesEmitted

			sliceText, endRune, partial, fitsWhole := sliceLineForBudget(rawLine, runeOffset, remainingBytes)
			if !fitsWhole && linesEmitted > 0 {
				nextLine = ln
				nextRune = runeOffset
				hasMore = true
				break
			}

			wl := WindowLine{Line: ln, Text: sliceText, Match: isMatch}
			if runeOffset > 0 || partial {
				wl.StartRune = runeOffset
				wl.EndRune = endRune
				wl.Partial = true
			}

			segLines = append(segLines, wl)
			linesEmitted++
			bytesEmitted += serializedWindowLineBytes(wl)
			if isMatch {
				hitsInPage++
			}

			if partial {
				nextLine = ln
				nextRune = endRune
				hasMore = true
				break
			}
		}

		if len(segLines) > 0 {
			segments = append(segments, WindowSegment{
				StartLine: segLines[0].Line,
				EndLine:   segLines[len(segLines)-1].Line,
				Lines:     segLines,
			})
		}
		if hasMore {
			break
		}
	}
	return segments, hitsInPage, nextLine, nextRune, hasMore
}

func lineMatchesAllTerms(line string, terms []string) bool {
	for _, term := range terms {
		if !strings.Contains(line, term) {
			return false
		}
	}
	return true
}

func appendMergedInterval(intervals []lineInterval, next lineInterval) []lineInterval {
	if len(intervals) == 0 {
		return append(intervals, next)
	}
	last := &intervals[len(intervals)-1]
	if next.start <= last.end+1 {
		if next.end > last.end {
			last.end = next.end
		}
		return intervals
	}
	return append(intervals, next)
}

func serializedWindowLineBytes(wl WindowLine) int {
	b, err := json.Marshal(wl)
	if err != nil {
		return len(wl.Text)
	}
	return len(b)
}

// sliceLineForBudget slices line starting at startRune to fit within budgetBytes
// of serialized JSON content, always splitting on UTF-8 rune boundaries.
// Returns (chunk, endRune, moreRemainsOnLine, fitWholeRemainingLine).
func sliceLineForBudget(line string, startRune, budgetBytes int) (string, int, bool, bool) {
	// Advance to startRune byte offset.
	startByte := 0
	if startRune > 0 {
		count := 0
		for byteIdx := range line {
			if count == startRune {
				startByte = byteIdx
				break
			}
			count++
		}
		if count < startRune {
			return "", startRune, false, true
		}
	}
	rem := line[startByte:]
	remRunes := utf8.RuneCountInString(rem)
	probe := WindowLine{Line: 999999, Text: rem, Match: true, StartRune: startRune, EndRune: startRune + remRunes, Partial: startRune > 0}
	if serializedWindowLineBytes(probe) <= budgetBytes {
		return rem, startRune + remRunes, false, true
	}

	// Binary search by rune count within rem to find the largest UTF-8 prefix
	// whose serialized WindowLine fits within WindowMaxBytes (at least 1 rune).
	runes := []rune(rem)
	if len(runes) == 0 {
		return "", startRune, false, true
	}
	capBytes := max(budgetBytes, 256)
	lo, hi := 1, len(runes)
	best := 1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		candidate := string(runes[:mid])
		testLine := WindowLine{
			Line:      999999,
			Text:      candidate,
			Match:     true,
			StartRune: startRune,
			EndRune:   startRune + mid,
			Partial:   true,
		}
		if serializedWindowLineBytes(testLine) <= capBytes {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	chunk := string(runes[:best])
	endRune := startRune + best
	moreRemains := best < len(runes)
	return chunk, endRune, moreRemains, !moreRemains
}
