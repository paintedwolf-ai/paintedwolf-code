package guidance

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
)

// TypedCitation is one typed citation from the reference of a shared finding.
type TypedCitation struct {
	Path    string
	Handle  string
	Line    int
	Excerpt string
	URL     string
	Raw     string
}

// FindingGroundingEval is the outcome of grounding one shared finding.
// Typed citation failures warn or block per grounding.yaml. Prose leaks are advisory:
// observed tokens in narrative never trigger FINDING_UNGROUNDED.
type FindingGroundingEval struct {
	Code      policycode.Code
	Offenders []string
	// UnreadFile is the command word of the first file that the reference names
	// and the author has not read.
	UnreadFile           string
	Grounded             bool
	ProseDuplicateTokens []string
	ProseDuplicateCount  int
	ProseAdvisoryTokens  []string
	ProseAdvisoryCount   int
}

var findingHandleLineRE = regexp.MustCompile(`^((?:[a-zA-Z0-9_-]+:)?[a-z]+#[1-9][0-9]*)(?::(\d+))?(?:\s+(.*))?$`)

// EvaluateFindingSummary checks one shared finding against the ledger.
func EvaluateFindingSummary(roots evidence.CitationRoots, summary, ref string, ev evidence.Ledger) FindingGroundingEval {
	var typed []TypedCitation
	if evidenceRef := noteEvidenceTypedCitation(ref); len(evidenceRef) > 0 {
		typed = evidenceRef
	}
	return evaluateNarrative(ev.WithOwnFolders(roots), strings.TrimSpace(summary), typed, ev)
}

func noteEvidenceTypedCitation(ref string) []TypedCitation {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	var out []TypedCitation
	for _, token := range citationList(ref) {
		out = append(out, parseCitationToken(token)...)
	}
	return out
}

var (
	citationSeparatorRE = regexp.MustCompile(`[,;]\s+|\s*\n\s*`)
	// citationHandleRE is a handle with at most a line, which a blank ends.
	citationHandleRE = regexp.MustCompile(`^(?:[a-zA-Z0-9_-]+:)?[a-z_]+#[1-9][0-9]*(?::[1-9][0-9]*)?$`)
)

// citationList splits a reference that names several sources. Handles and
// addresses may stand with only blanks or commas between them; paths need a
// comma or semicolon and a blank, since a name can hold either. Anything else is
// one source.
func citationList(ref string) []string {
	words := strings.FieldsFunc(ref, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' })
	if !slices.ContainsFunc(words, func(w string) bool { return !citationHandleRE.MatchString(w) && !isURLToken(w) }) {
		return words
	}
	parts := slices.DeleteFunc(citationSeparatorRE.Split(ref, -1), func(p string) bool { return p == "" })
	if slices.ContainsFunc(parts, func(p string) bool { return strings.ContainsFunc(p, unicode.IsSpace) }) {
		return []string{ref}
	}
	return parts
}

func isURLToken(token string) bool {
	return strings.HasPrefix(token, "http://") || strings.HasPrefix(token, "https://")
}

func evaluateNarrative(roots evidence.CitationRoots, narrative string, typed []TypedCitation, ev evidence.Ledger) FindingGroundingEval {
	var offenders []string
	seen := map[string]struct{}{}
	unread := ""

	for _, cite := range typed {
		if !typedCitationGrounded(roots, cite, ev) {
			raw := strings.TrimSpace(cite.Raw)
			if raw == "" {
				raw = citationDisplay(cite)
			}
			addOffender(&offenders, seen, raw)
			if unread == "" && cite.Path != "" {
				unread = fileOperand(roots, ev, cite.Path)
			}
		}
	}

	ch := BuildTypedChannel(roots, ev, typed)
	proseEval := EvaluateWorkerProseLeaks(WorkerNarrativeInput{Brief: narrative}, ev, ch)

	if len(offenders) > 0 {
		return FindingGroundingEval{
			Code:                 policycode.FindingUngrounded,
			Offenders:            offenders,
			UnreadFile:           unread,
			ProseDuplicateTokens: append([]string(nil), proseEval.DuplicateTokens...),
			ProseDuplicateCount:  len(proseEval.DuplicateTokens),
			ProseAdvisoryTokens:  append([]string(nil), proseEval.AdvisoryLeakTokens...),
			ProseAdvisoryCount:   len(proseEval.AdvisoryLeakTokens),
		}
	}
	return FindingGroundingEval{
		Grounded:             true,
		ProseDuplicateTokens: append([]string(nil), proseEval.DuplicateTokens...),
		ProseDuplicateCount:  len(proseEval.DuplicateTokens),
		ProseAdvisoryTokens:  append([]string(nil), proseEval.AdvisoryLeakTokens...),
		ProseAdvisoryCount:   len(proseEval.AdvisoryLeakTokens),
	}
}

// BuildTypedChannel collects typed citation tokens for prose leak membership tests.
func BuildTypedChannel(roots evidence.CitationRoots, ev evidence.Ledger, typed []TypedCitation) TypedChannel {
	ch := TypedChannel{
		Paths:     map[string]struct{}{},
		PathLines: map[string]struct{}{},
		URLs:      map[string]struct{}{},
	}
	for _, cite := range typed {
		if url := strings.TrimSpace(cite.URL); url != "" {
			ch.URLs[url] = struct{}{}
		}
		path := strings.TrimSpace(cite.Path)
		if path == "" && strings.TrimSpace(cite.Handle) != "" {
			if rec, ok := evidence.ResolveHandle(ev, cite.Handle); ok {
				path = rec.PrimaryLedgerPath()
			}
		}
		if path != "" {
			if rel := evidence.NormalizeResolvePath(roots, path); rel != "" {
				path = rel
			} else {
				path = filepath.ToSlash(path)
			}
			ch.Paths[path] = struct{}{}
			if cite.Line > 0 {
				ch.PathLines[pathLineKey(path, cite.Line)] = struct{}{}
			}
		}
		if handle := strings.TrimSpace(cite.Handle); handle != "" {
			if rec, ok := evidence.ResolveHandle(ev, handle); ok && rec.PrimaryLedgerPath() != "" {
				path = rec.PrimaryLedgerPath()
				ch.Paths[path] = struct{}{}
				if cite.Line > 0 {
					ch.PathLines[pathLineKey(path, cite.Line)] = struct{}{}
				}
			}
		}
	}
	return ch
}

func typedCitationGrounded(roots evidence.CitationRoots, cite TypedCitation, ev evidence.Ledger) bool {
	if cite.Line < 0 {
		return false
	}
	handle := strings.TrimSpace(cite.Handle)
	path := strings.TrimSpace(cite.Path)
	line := cite.Line
	excerpt := strings.TrimSpace(cite.Excerpt)
	if url := strings.TrimSpace(cite.URL); url != "" {
		return evidence.VerifyURLObserved(ev, url)
	}
	if handle != "" {
		if line > 0 || excerpt != "" {
			p := path
			if p == "" {
				if rec, ok := evidence.ResolveHandle(ev, handle); ok {
					p = rec.PrimaryLedgerPath()
				}
			}
			return evidence.ExcerptMatchesHandle(ev, handle, p, line, excerpt)
		}
		_, ok := evidence.ResolveHandle(ev, handle)
		return ok
	}
	if path == "" {
		return true
	}
	if pathPart, ln, ok := evidence.SplitPathLineToken(path); ok {
		path = pathPart
		if line <= 0 {
			line = ln
		}
	}
	res := evidence.Resolve(roots, evidence.Triple{
		Path: path, Line: line, Excerpt: excerpt,
	}, ev, "")
	if excerpt != "" {
		return res.Verdict == evidence.VerdictMatched
	}
	return res.Verdict.Grounded()
}

func citationDisplay(cite TypedCitation) string {
	if cite.Handle != "" {
		if cite.Line > 0 {
			return cite.Handle + ":" + strconv.Itoa(cite.Line)
		}
		return cite.Handle
	}
	if cite.Path != "" && cite.Line > 0 {
		return cite.Path + ":" + strconv.Itoa(cite.Line)
	}
	return cite.Path
}

func parseCitationToken(token string) []TypedCitation {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	if isURLToken(token) {
		return []TypedCitation{{URL: token, Raw: token}}
	}
	if m := findingHandleLineRE.FindStringSubmatch(token); m != nil {
		cite := TypedCitation{Handle: m[1], Raw: token}
		if m[2] != "" {
			n, err := strconv.Atoi(m[2])
			if err != nil || n <= 0 {
				cite.Line = -1
			} else {
				cite.Line = n
			}
		}
		if m[3] != "" {
			cite.Excerpt = strings.Trim(strings.TrimSpace(m[3]), `"'`)
		}
		return []TypedCitation{cite}
	}
	if evidence.HandleGrammar.MatchString(token) {
		return []TypedCitation{{Handle: token, Raw: token}}
	}
	if path, line, ok := evidence.SplitPathLineToken(token); ok {
		return []TypedCitation{{Path: path, Line: line, Raw: token}}
	}
	if first, rest, ok := strings.Cut(token, " "); ok {
		if path, line, ok := evidence.SplitPathLineToken(first); ok {
			return []TypedCitation{{
				Path:    path,
				Line:    line,
				Excerpt: strings.Trim(strings.TrimSpace(rest), `"'`),
				Raw:     token,
			}}
		}
	}
	return []TypedCitation{{Path: filepath.ToSlash(token), Raw: token}}
}
