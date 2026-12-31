package evidence

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ObservedCitation is one ledger token used for citation membership.
type ObservedCitation struct {
	Token    string
	Path     string
	Line     int
	URL      string
	Kind     string
	Fidelity string
}

// InitLedger returns an empty evidence ledger.
func InitLedger() Ledger {
	return Ledger{
		Handles:      make(map[string]Record),
		ByPath:       make(map[string][]string),
		byPathOrder:  make(map[string][]string),
		PathFidelity: make(map[string]string),
	}
}

func indexLedgerPath(ev *Ledger, handle, relPath, tier string) {
	if ev == nil || handle == "" {
		return
	}
	relPath = NormalizeLedgerPath(relPath)
	if relPath == "" {
		return
	}
	ev.ByPath[relPath] = append(ev.ByPath[relPath], handle)
	if ev.PathFidelity == nil {
		ev.PathFidelity = make(map[string]string)
	}
	ev.PathFidelity[relPath] = mergePathFidelity(ev.PathFidelity[relPath], tier)
}

func ledgerPaths(ev Ledger) map[string]struct{} {
	out := make(map[string]struct{})
	for path := range ev.ByPath {
		if path != "" {
			out[path] = struct{}{}
		}
	}
	return out
}

// ObservedURLsFromEvidence collects every URL recorded on ledger handles — the primary
// plus every URL the result body named, so a citation of any search result grounds.
func ObservedURLsFromEvidence(ev Ledger) map[string]struct{} {
	out := make(map[string]struct{})
	for handle, rec := range ev.Handles {
		if ev.BodyUnavailable(handle) {
			continue
		}
		for _, u := range ObservedURLsForRecord(rec) {
			out[u] = struct{}{}
		}
	}
	return out
}

// URLSeen reports whether url appeared in web tool evidence for this run.
func (ev Ledger) URLSeen(url string) bool {
	return VerifyURLObserved(ev, url)
}

// ObservedPathsSorted returns normalized repo-relative paths from evidence in stable order.
func ObservedPathsSorted(ev Ledger) []string {
	paths := ledgerPaths(ev)
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for p := range paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ObservedURLsSorted returns observed URLs in stable order.
func ObservedURLsSorted(ev Ledger) []string {
	urls := ObservedURLsFromEvidence(ev)
	if len(urls) == 0 {
		return nil
	}
	out := make([]string, 0, len(urls))
	for u := range urls {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// touchPath records a path token the tool result observed, resolved to its
// durable (root, scope-relative) identity. The first observed path becomes
// the record's primary Path/RootID; a path seen under any other root keeps
// every root in paths.owners, so one relative path in two folders is two files.
func (rec *Record) touchPath(roots CitationRoots, token, tier string) {
	if rec == nil {
		return
	}
	// A path observed at no declared tier is not recorded: an omitted tier must
	// not read as the most trusted one.
	if fidelityRank(tier) == 0 {
		return
	}
	rec.touchIdentity(ResolvePathIdentity(roots, token), tier)
}

func (rec *Record) touchIdentity(id PathIdentity, tier string) {
	if id.ScopeRel == "" {
		return
	}
	if rec.Path == "" {
		rec.Path = id.ScopeRel
		rec.RootID = id.RootID
	}
	if rec.Fidelity == "" {
		rec.Fidelity = tier
	} else {
		rec.Fidelity = mergePathFidelity(rec.Fidelity, tier)
	}
	if rec.paths.tiers == nil {
		rec.paths.tiers = make(map[string]string)
	}
	rec.paths.tiers[id.ScopeRel] = mergePathFidelity(rec.paths.tiers[id.ScopeRel], tier)
	indexed := slices.Contains(rec.paths.touched, id.ScopeRel)
	var owners []string
	if indexed || rec.Path == id.ScopeRel {
		owners = rec.pathRootIDs(id.ScopeRel)
	}
	if !slices.Contains(owners, id.RootID) {
		owners = append(slices.Clone(owners), id.RootID)
		if len(owners) > 1 || id.RootID != rec.RootID {
			if rec.paths.owners == nil {
				rec.paths.owners = make(map[string][]string)
			}
			rec.paths.owners[id.ScopeRel] = owners
		}
	}
	if !indexed {
		rec.paths.touched = append(rec.paths.touched, id.ScopeRel)
	}
}

// touchURL records a URL the tool result named: the first becomes the primary (the
// persisted url column), and every distinct URL is retained so a citation of any one
// of them grounds — the URL parallel to touchPath.
func (rec *Record) touchURL(rawURL string) {
	if rec == nil {
		return
	}
	url := strings.TrimSpace(rawURL)
	if url == "" {
		return
	}
	if rec.URL == "" {
		rec.URL = url
	}
	for _, existing := range rec.urls.touched {
		if existing == url {
			return
		}
	}
	rec.urls.touched = append(rec.urls.touched, url)
}

// showURL remembers an address a read page displayed. It is not a source the
// chat read, so it grounds no citation.
func (rec *Record) showURL(rawURL string) {
	if rec == nil {
		return
	}
	url := strings.TrimSpace(rawURL)
	if url == "" || slices.Contains(rec.urls.shown, url) {
		return
	}
	rec.urls.shown = append(rec.urls.shown, url)
}

// URLStanding is how a ledger knows an address, weakest first.
type URLStanding uint8

const (
	// URLUnknown is an address no record carries.
	URLUnknown URLStanding = iota
	// URLDisplayed is an address a read page displayed.
	URLDisplayed
	// URLSource is an address a tool returned or read.
	URLSource
)

// StandingOfURL reports the strongest way the ledger recorded exactly this
// address.
func StandingOfURL(ev Ledger, rawURL string) URLStanding {
	url := strings.TrimSpace(rawURL)
	if url == "" {
		return URLUnknown
	}
	if VerifyURLObserved(ev, url) {
		return URLSource
	}
	for _, rec := range ev.Handles {
		if slices.Contains(rec.urls.shown, url) {
			return URLDisplayed
		}
	}
	return URLUnknown
}

// ObservedURLsForRecord returns distinct URLs observed on a record.
func ObservedURLsForRecord(rec Record) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if _, ok := seen[u]; ok {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	add(rec.URL)
	for _, u := range rec.urls.touched {
		add(u)
	}
	return out
}

// touchURLTitle remembers the title a tool reported for a page it observed.
func (rec *Record) touchURLTitle(rawURL, title string) {
	if rec == nil {
		return
	}
	rawURL, title = strings.TrimSpace(rawURL), strings.TrimSpace(title)
	if rawURL == "" || title == "" {
		return
	}
	if rec.urls.titles == nil {
		rec.urls.titles = make(map[string]string)
	}
	rec.urls.titles[rawURL] = title
}

// URLTitles returns the page titles this record observed, keyed by URL.
func (rec Record) URLTitles() map[string]string {
	if len(rec.urls.titles) == 0 {
		return nil
	}
	out := make(map[string]string, len(rec.urls.titles))
	for u, t := range rec.urls.titles {
		out[u] = t
	}
	return out
}

// GrepMatchStats counts a search record's matching lines and the distinct
// files they fell in. Zero for records that hold no match lines.
func GrepMatchStats(rec Record) (lines, paths int) {
	for _, byLine := range rec.grepLines {
		if len(byLine) == 0 {
			continue
		}
		paths++
		lines += len(byLine)
	}
	return lines, paths
}

func pathTrustOnRecord(rec Record, path string) string {
	path = NormalizeLedgerPath(path)
	if rec.paths.tiers != nil {
		if t, ok := rec.paths.tiers[path]; ok && t != "" {
			return t
		}
	}
	// No tier on the path or the record claims none; callers fall back to the
	// record's declared shape tier rather than the highest one.
	return strings.TrimSpace(rec.Fidelity)
}

func IndexedPathsForRecord(rec Record) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = NormalizeLedgerPath(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	add(rec.Path)
	for _, p := range rec.paths.touched {
		add(p)
	}
	for p := range rec.grepLines {
		add(p)
	}
	return out
}

// ContentPathsForRecord returns the ledger keys of paths whose file contents
// were exposed in rec (as opposed to directory listings or zero-match
// searches): session-folder display keys on stamped records, so the same
// relative path in two folders stays two paths.
func ContentPathsForRecord(rec Record) []string {
	switch rec.Kind {
	case "read":
		if len(rec.Body) > 0 || len(rec.LineRanges) > 0 || rec.SourceDelivery != nil {
			return DisplayPathsForRecord(rec)
		}
		return nil
	case "grep", "summary":
		seen := map[string]struct{}{}
		var out []string
		for p, byLine := range rec.grepLines {
			if len(byLine) == 0 {
				continue
			}
			for _, key := range recordDisplayKeys(rec, NormalizeLedgerPath(p)) {
				if _, ok := seen[key]; !ok {
					seen[key] = struct{}{}
					out = append(out, key)
				}
			}
		}
		sort.Strings(out)
		return out
	default:
		return nil
	}
}

// ExternalContent is content from outside the workspace that a file or a stream
// holds. A record row can hold it without naming an address.
type ExternalContent struct {
	Held bool
	URLs []string
}

// ExternalContentFrom is the content urls delivered.
func ExternalContentFrom(urls ...string) ExternalContent {
	return ExternalContent{Held: len(urls) > 0, URLs: urls}
}

// Add joins other's content into c.
func (c *ExternalContent) Add(other ExternalContent) {
	c.Held = c.Held || other.Held || len(other.URLs) > 0
	for _, u := range other.URLs {
		if u = strings.TrimSpace(u); u != "" && !slices.Contains(c.URLs, u) {
			c.URLs = append(c.URLs, u)
		}
	}
}

// Equal reports whether c and other represent the same external content state.
func (c ExternalContent) Equal(other ExternalContent) bool {
	return c.Held == other.Held && slices.Equal(c.URLs, other.URLs)
}

// Clone returns a copy of c with an independent URL slice.
func (c ExternalContent) Clone() ExternalContent {
	return ExternalContent{Held: c.Held, URLs: slices.Clone(c.URLs)}
}

type governingCustody struct {
	rec   Record
	spec  int
	order int
}

func (ev Ledger) collectCustody(p string, tree bool, spec int, dst []governingCustody) []governingCustody {
	handles := ev.byPathOrder[p]
	if len(handles) == 0 {
		handles = ev.ByPath[p]
	}
	for i, h := range handles {
		rec, ok := ev.Handles[h]
		if !ok || rec.SupersededBy != "" || !ReplacesWholeFileCustody(rec) || rec.Custody.Tree != tree {
			continue
		}
		dst = append(dst, governingCustody{rec: rec, spec: spec, order: i})
	}
	return dst
}

// ExternalCustody returns the external content from every live external-custody
// record governing any of paths that has not been covered by a newer (or,
// within the same custody sequence, more specific) whole-file replacement.
// Partial local mutations (edit, replace_lines, jq_edit, code_rewrite) preserve
// existing external custody on the remaining file content, while a whole-file
// replacement (write, restore_version, delete, or a newer external download)
// supersedes older custody up to its EffectiveCoversUpTo bound.
func ExternalCustody(ev Ledger, paths []string) ExternalContent {
	return externalCustody(ev, paths, -1)
}

// A local replacement can cover only committed records observed before it.
// Pending writes carry no sequence and always remain visible.
func externalCustody(ev Ledger, paths []string, covered int) ExternalContent {
	var out ExternalContent
	if len(paths) == 0 || (len(ev.ByPath) == 0 && len(ev.pending) == 0) {
		return out
	}
	for _, rawPath := range paths {
		p := NormalizeLedgerPath(rawPath)
		if p == "" {
			continue
		}
		out.Add(ev.pending[p].Content())
		records := ev.collectCustody(p, false, len(p)+1, nil)
		// A tree covers the directory itself (its listing names what arrived) and every path below it.
		for dir := p; dir != ""; dir = FolderOfKey(dir) {
			if pending := ev.pending[dir]; pending.Folder {
				out.Add(pending.Content())
			}
			records = ev.collectCustody(dir, true, len(dir), records)
		}
		if len(records) == 0 {
			continue
		}
		sort.Slice(records, func(i, j int) bool {
			if records[i].rec.Custody.Seq != records[j].rec.Custody.Seq {
				return records[i].rec.Custody.Seq < records[j].rec.Custody.Seq
			}
			if records[i].spec != records[j].spec {
				return records[i].spec < records[j].spec
			}
			return records[i].order < records[j].order
		})
		hasLater := false
		maxLaterBound := -1
		for i := len(records) - 1; i >= 0; {
			seq := records[i].rec.Custody.Seq
			if seq <= covered {
				break
			}
			// Within one custody sequence, the nearest/latest record (records[i])
			// covers every shallower/earlier record in the same sequence.
			winner := records[i]
			groupBound := winner.rec.EffectiveCoversUpTo()
			j := i - 1
			for j >= 0 && records[j].rec.Custody.Seq == seq {
				if b := records[j].rec.EffectiveCoversUpTo(); b > groupBound {
					groupBound = b
				}
				j--
			}
			if (!hasLater || seq > maxLaterBound) && winner.rec.Custody.External {
				out.Add(ExternalContent{
					Held: true,
					URLs: slices.DeleteFunc(slices.Clone(ObservedURLsForRecord(winner.rec)), isSyntacticLoopbackURL),
				})
			}
			if !hasLater || groupBound > maxLaterBound {
				maxLaterBound = groupBound
				hasLater = true
			}
			i = j
		}
	}
	return out
}

// latestCustody is the newest live record that sets whole-file custody on p:
// a file record when tree is false, a directory's tree record when true.
func (ev Ledger) latestCustody(p string, tree bool) (Record, bool) {
	handles := ev.byPathOrder[p]
	if len(handles) == 0 {
		handles = ev.ByPath[p]
	}
	for i := len(handles) - 1; i >= 0; i-- {
		rec, ok := ev.Handles[handles[i]]
		if !ok || rec.SupersededBy != "" || !ReplacesWholeFileCustody(rec) || rec.Custody.Tree != tree {
			continue
		}
		return rec, true
	}
	return Record{}, false
}

// MaxCustodySeq returns the highest custody sequence number across live
// custody-setting records in the ledger.
func (ev Ledger) MaxCustodySeq() int {
	var maxSeq int
	for _, rec := range ev.Handles {
		if rec.SupersededBy != "" || !ReplacesWholeFileCustody(rec) {
			continue
		}
		if rec.Custody.Seq > maxSeq {
			maxSeq = rec.Custody.Seq
		}
	}
	return maxSeq
}

// ReplacesWholeFileCustody reports whether rec replaces whole-file custody on its indexed paths.
func ReplacesWholeFileCustody(rec Record) bool {
	switch strings.ToLower(strings.TrimSpace(rec.Kind)) {
	case "delete":
		return true
	case "write":
		return !toolcontract.IsClass(rec.SourceTool, toolcontract.ClassPartialFileChange) && len(rec.LineRanges) == 0
	case "http_response", "web":
		return rec.Custody.External
	default:
		return false
	}
}

// ApplyExternalCustody marks rec as having ingested content from external-custody files
// and attaches the originating external URLs.
func ApplyExternalCustody(rec *Record, content ExternalContent) {
	if rec == nil || !content.Held {
		return
	}
	rec.UntrustedContent = true
	rec.Custody.External = true
	for _, u := range content.URLs {
		rec.touchURL(u)
	}
}

func (rec *Record) addGrepLine(relPath string, line int, content string) {
	if rec == nil || relPath == "" || line <= 0 {
		return
	}
	if rec.grepLines == nil {
		rec.grepLines = make(map[string]map[int]string)
	}
	if rec.grepLines[relPath] == nil {
		rec.grepLines[relPath] = make(map[int]string)
	}
	if strings.TrimSpace(content) != "" {
		rec.grepLines[relPath][line] = content
	}
}

// LineRangesCover reports whether the line ranges in newRanges completely cover
// all line ranges in oldRanges. An oldRanges slice with zero ranges counts as covered.
func LineRangesCover(newRanges, oldRanges []LineRange) bool {
	if len(oldRanges) == 0 {
		return true
	}
	if len(newRanges) == 0 {
		return false
	}
	mergedNew := mergeLineRanges(newRanges)
	mergedOld := mergeLineRanges(oldRanges)
	for _, o := range mergedOld {
		covered := false
		for _, n := range mergedNew {
			if n.Start <= o.Start && n.End >= o.End {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func mergeLineRanges(ranges []LineRange) []LineRange {
	if len(ranges) <= 1 {
		return append([]LineRange(nil), ranges...)
	}
	sorted := make([]LineRange, 0, len(ranges))
	for _, r := range ranges {
		if r.Start > 0 && r.End >= r.Start {
			sorted = append(sorted, r)
		}
	}
	if len(sorted) <= 1 {
		return sorted
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start == sorted[j].Start {
			return sorted[i].End < sorted[j].End
		}
		return sorted[i].Start < sorted[j].Start
	})
	out := []LineRange{sorted[0]}
	for _, next := range sorted[1:] {
		last := &out[len(out)-1]
		if next.Start <= last.End+1 {
			if next.End > last.End {
				last.End = next.End
			}
		} else {
			out = append(out, next)
		}
	}
	return out
}
