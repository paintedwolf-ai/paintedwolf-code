package sourceview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	maxShownChangeLines = 40
	maxShownChangeBytes = 2000
)

// Replaced is the content that a command is about to take away by writing over
// a file, moving another file over it or removing it.
type Replaced struct {
	Abs string
	// Removes is set when the file itself goes away.
	Removes bool
	SHA256  string
	// Content is the file as stored, or nil when it is not held.
	Content []byte
	// Document is the open document that holds the text instead of the file.
	Document *tools.EditorDocumentText
	// StagedObject is set when the content is what Git's index holds for the file,
	// and names it in Git's store.
	StagedObject string
	// StagedHere is set when the session itself staged the file.
	StagedHere bool
}

// UnseenChange is a change that a command takes away although the session has
// not read it.
type UnseenChange struct {
	replaced             Replaced
	display, rootID, rel string
	label, fileID        string
	branch               sourcebranch.ID
	sha                  string
	person, outside      bool
	unknown              bool
	// unrecorded is set when the text was only ever staged, and not by the session.
	unrecorded bool
	// duringRun is set when the change was saved while a program of the command ran.
	duringRun bool
	agents    []string
	// known is the newest content that the session read or wrote itself.
	known sourceledger.Version
}

// CheckReplaced stops a command that would take away a change that the session
// has not read and that somebody else certainly made. A change that the command
// may still take away is returned, to be reported once it is gone.
func CheckReplaced(ctx context.Context, tc tools.ToolContext, files ...Replaced) ([]UnseenChange, error) {
	var allowed, stopped []UnseenChange
	var shown *toolrejection.ShownSource
	for _, file := range files {
		change, ok := unseenChange(ctx, tc, file)
		if !ok {
			continue
		}
		if !change.certain() || change.readByProgram(ctx) {
			allowed = append(allowed, change)
			continue
		}
		lines, ok := change.changedLines(ctx, tc)
		if !ok {
			allowed = append(allowed, change)
			continue
		}
		if shown == nil {
			shown = lines
		}
		stopped = append(stopped, change)
	}
	if len(stopped) == 0 {
		return allowed, nil
	}
	first := stopped[0]
	data := map[string]any{
		"path": first.display, "file_removal": first.replaced.Removes,
		"change_by_person": first.person, "change_outside": first.outside,
		"change_first_line": shown.FirstLine, "change_last_line": shown.LastLine,
		"change_text": strings.TrimSuffix(shown.Text, "\n"), "change_lines_left_out": shown.LeftOut, "change_only_removes": shown.OnlyRemoves,
	}
	if len(first.agents) > 0 {
		data["changing_agents"] = first.agents
	}
	if first.StagedObject() != "" {
		data["change_staged"], data["change_author_unknown"] = true, first.unrecorded
	}
	others := map[string][]string{}
	for _, change := range stopped[1:] {
		name := "other_unread_files"
		if change.StagedObject() != "" {
			name = "other_unread_staged"
		}
		others[name] = append(others[name], change.display)
	}
	for name, files := range others {
		data[name] = files
	}
	return nil, &toolrejection.ChangeRefused{Err: &toolrejection.ToolReject{Code: policycode.FileChangeNotRead, Data: data, BeforeEffect: true, NoFallback: true, Shown: shown}}
}

// ReportReplaced records that the changes are gone from their files, and where
// the content before is kept.
func ReportReplaced(ctx context.Context, tc tools.ToolContext, changes ...UnseenChange) {
	if len(changes) == 0 || tc.Effects.Out == nil {
		return
	}
	files := func(holds func(UnseenChange) bool) []string {
		var out []string
		for _, change := range changes {
			if holds(change) && change.display != "" && !slices.Contains(out, change.display) {
				out = append(out, change.display)
			}
		}
		return out
	}
	var agents, stagedObjects, earlier, missing []string
	for _, change := range changes {
		agents = append(agents, change.agents...)
		if obj := change.StagedObject(); obj != "" {
			stagedObjects = append(stagedObjects, obj)
			continue
		}
		if kept := change.keptPath(ctx, tc); kept != "" {
			earlier = append(earlier, kept)
		} else {
			missing = append(missing, change.display)
		}
	}
	details := map[string]any{
		"unread_saved_during_run": files(func(c UnseenChange) bool { return c.duringRun }),
		"unread_unstaged":         files(func(c UnseenChange) bool { return !c.duringRun && c.StagedObject() != "" }),
		"unread_removed":          files(func(c UnseenChange) bool { return !c.duringRun && c.StagedObject() == "" && c.replaced.Removes }),
		"unread_replaced":         files(func(c UnseenChange) bool { return !c.duringRun && c.StagedObject() == "" && !c.replaced.Removes }),
		"changed_by_person":       files(func(c UnseenChange) bool { return c.person }),
		"changed_by_agents":       files(func(c UnseenChange) bool { return len(c.agents) > 0 }),
		"changing_agents":         distinct(agents),
		"changed_outside":         files(func(c UnseenChange) bool { return c.outside }),
		"staged_by_unknown":       files(func(c UnseenChange) bool { return c.StagedObject() != "" && (c.unknown || c.unrecorded) }),
		"staged_text_objects":     distinct(stagedObjects),
		"changed_by_unknown":      files(func(c UnseenChange) bool { return c.StagedObject() == "" && c.unknown }),
		"earlier_content":         distinct(earlier),
		"earlier_content_missing": distinct(missing),
	}
	maps.DeleteFunc(details, func(_ string, value any) bool { return len(value.([]string)) == 0 })
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithFeedback(policycode.UnreadChangeReplaced, details, &api.FeedbackSubject{Kind: "path", ID: changes[0].display})
	})
}

// distinct is values without blanks and repeats, in order.
func distinct(values []string) []string {
	var out []string
	for _, value := range values {
		if value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

// unseenChange compares a file with what the session last read or wrote of it.
// It reports false when the session knows the content, or never knew the file.
func unseenChange(ctx context.Context, tc tools.ToolContext, file Replaced) (UnseenChange, bool) {
	change := UnseenChange{replaced: file, sha: file.SHA256}
	branch, rootID, rel, ok := LedgerLocation(tc, file.Abs)
	history := tc.Source.History.Files
	if !ok || history == nil || tc.Source.History.Reads == nil || file.Document == nil && file.Content != nil && len(file.Content) == 0 {
		return change, false
	}
	root, _, _ := tc.RecordedLocation(file.Abs)
	change.branch, change.rootID, change.rel = branch, rootID, rel
	change.label = labelOf(root)
	change.display = tc.WrittenPath(file.Abs)
	if file.Document != nil {
		change.sha = file.Document.SHA256
	}
	pins := readingsAt(ctx, tc, rootID, rel)
	if file.StagedObject == "" {
		// For a file, text that came back after a later reading is a change too.
		pins = nil
		if pin, read := lastReadAt(ctx, tc, rootID, rel); read {
			pins = append(pins, pin)
		}
	}
	read := len(pins) > 0
	if slices.ContainsFunc(pins, file.holds) || readDocument(ctx, tc, file.Document) {
		return change, false
	}
	head, err := history.ResolveHead(ctx, tc.Identity.ProjectID, branch, rootID, rel)
	if err != nil {
		if !errors.Is(err, sourceledger.ErrHistoryNotFound) {
			slog.WarnContext(ctx, "history of a replaced file is not known", "error", err)
		}
		change.unknown = true
		return change, read
	}
	change.fileID = head.FileID
	recorded, err := history.QueryFileVersions(ctx, tc.Identity.ProjectID, head.FileID, maxVersionsSinceRead, 0)
	if err != nil {
		slog.WarnContext(ctx, "versions of a replaced file are not known", "error", err)
		change.unknown = true
		return change, read
	}
	versions := recorded.Versions
	if file.StagedObject != "" {
		saved := slices.IndexFunc(versions, func(v sourceledger.Version) bool { return v.BranchID == branch && v.ContentSHA256 == change.sha })
		if saved < 0 {
			return change.neverSaved(versions, pins, tc.Identity.SessionID), read
		}
		versions = versions[saved:]
	} else if head.SHA256 != change.sha && !slices.ContainsFunc(recorded.Versions, func(v sourceledger.Version) bool {
		return file.Document != nil && v.ContentSHA256 == change.sha
	}) {
		change.addUnrecorded(tc)
	}
	path, known := rel, false
	for _, version := range versions {
		if version.BranchID != branch {
			continue
		}
		if version.Path != "" && version.Path != path {
			path = version.Path
			if earlier, ok := lastReadAt(ctx, tc, version.RootID, path); ok {
				pins, read = append(pins, earlier), true
			}
		}
		if pinned(pins, version) || wroteWhole(version, tc.Identity.SessionID) {
			change.known, known = version, true
			break
		}
		change.addVersion(version, tc.Identity.SessionID)
	}
	if !known {
		change.person, change.outside, change.unknown, change.agents = false, false, true, nil
		return change, read
	}
	return change, change.certain() || change.unknown
}

// neverSaved is the change for staged text that the history of the file does not
// hold. The last version that the session knows shows what is different in it.
func (c UnseenChange) neverSaved(versions []sourceledger.Version, pins []toolcontract.SourcePin, session string) UnseenChange {
	at := slices.IndexFunc(versions, func(v sourceledger.Version) bool {
		return v.BranchID == c.branch && (pinned(pins, v) || wroteWhole(v, session))
	})
	if at < 0 || c.replaced.StagedHere {
		c.unknown = true
		return c
	}
	c.known, c.unrecorded = versions[at], true
	return c
}

func pinned(pins []toolcontract.SourcePin, version sourceledger.Version) bool {
	return slices.ContainsFunc(pins, func(pin toolcontract.SourcePin) bool { return pin.SHA256 == version.ContentSHA256 })
}

// readByProgram reports whether the program read the content that it takes away.
func (c *UnseenChange) readByProgram(ctx context.Context) bool {
	return evidence.ProgramHasRead(ctx, c.rootID, c.rel, c.sha) ||
		c.replaced.Document != nil && evidence.ProgramHasRead(ctx, c.rootID, c.rel, digestOf([]byte(c.replaced.Document.Text)))
}

// Path is the absolute path of the file.
func (c *UnseenChange) Path() string { return c.replaced.Abs }

// StagedObject names staged text in Git's store. It is empty for a file.
func (c *UnseenChange) StagedObject() string { return c.replaced.StagedObject }

// certain reports whether somebody other than the session made a change.
func (c *UnseenChange) certain() bool {
	return c.person || c.outside || c.unrecorded || len(c.agents) > 0
}

// readDocument reports whether the session read all of the open document as it is.
func readDocument(ctx context.Context, tc tools.ToolContext, open *tools.EditorDocumentText) bool {
	documents, ok := tools.ProjectDocuments(tc)
	if !ok || open == nil {
		return false
	}
	base, err := documents.AgentReadBase(ctx, tc.Identity.ProjectID, tc.Identity.SessionID, open.ID, nil)
	return err == nil && base.Text == open.Text
}

func labelOf(root projectroot.RootRef) string {
	if label := strings.TrimSpace(root.Label); label != "" {
		return label
	}
	return root.ID
}

func (r Replaced) holds(pin toolcontract.SourcePin) bool {
	if r.Document != nil {
		return pin.SHA256 == r.Document.SHA256 || pin.SHA256 == digestOf([]byte(r.Document.Text))
	}
	if r.Content == nil {
		return pin.SHA256 == r.SHA256
	}
	digest := NewTextDigest()
	_, _ = digest.Write(r.Content)
	return digest.matches(pin)
}

func digestOf(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// wroteWhole reports whether the session itself wrote all of the content. What
// its Git command replaced is in a commit, or was checked then.
func wroteWhole(version sourceledger.Version, session string) bool {
	for _, author := range versionAuthors(version, session) {
		if author.class != sourceledger.ActorYou {
			return false
		}
	}
	return version.Cause == sourceledger.CauseAgentReplacement || version.Cause == sourceledger.CauseGitOperation ||
		version.Op == api.SourceChangeOpCreate || version.Op == api.SourceChangeOpDelete
}

// addUnrecorded counts a change that the history does not hold yet: text that the
// person types in the editor, or a change on disk. A command of this session
// that still runs may have made the latter.
func (c *UnseenChange) addUnrecorded(tc tools.ToolContext) {
	if c.replaced.Document != nil {
		c.person = true
		return
	}
	windows := tc.Source.History.Windows
	if windows != nil && len(windows.OpenSessionWindows(tc.Identity.ProjectID, tc.Identity.SessionID)) > 0 {
		c.unknown = true
		return
	}
	c.outside = true
}

func (c *UnseenChange) addVersion(version sourceledger.Version, session string) {
	if version.Cause == sourceledger.CauseUnclaimedCommand {
		c.unknown = true
		return
	}
	authored := func(origin api.SourceChangeOrigin, by, label, job string) {
		switch sourceledger.ClassifyActor(origin, by, session) {
		case sourceledger.ActorYou:
		case sourceledger.ActorUser:
			c.person = true
		case sourceledger.ActorAgent:
			c.addAgent(sourceledger.ActorDetail(label, job))
		case sourceledger.ActorExternal:
			switch {
			case by == "":
				c.outside = true
			case by == session:
				c.unknown = true
			default:
				c.addAgent(sourceledger.ActorDetail(label, job))
			}
		default:
			c.unknown = true
		}
	}
	if len(version.Contributors) == 0 {
		authored(version.Origin, version.SessionID, version.ActorLabel, version.JobID)
		return
	}
	for _, by := range version.Contributors {
		authored(by.Origin, by.SessionID, by.ActorLabel, by.JobID)
	}
}

func (c *UnseenChange) addAgent(name string) {
	if !slices.Contains(c.agents, name) {
		c.agents = append(c.agents, name)
	}
}

// changedLines returns the lines of the present text that differ from the text
// that the session knew. It reports false when one of them is no text.
func (c *UnseenChange) changedLines(ctx context.Context, tc tools.ToolContext) (*toolrejection.ShownSource, bool) {
	earlier, err := tc.Source.History.Files.ReadRestorableVersion(ctx, tc.Identity.ProjectID, c.known.ID)
	if err != nil {
		return nil, false
	}
	before, now := earlier.Content, c.replaced.Content
	revision := toolcontract.ExecutionRevision{RootID: c.rootID, Path: c.rel, Mode: toolcontract.PublishedDiskRevision,
		DiskSHA256: c.sha, Representation: toolcontract.UTF8SourceBytes, ContentSHA256: c.sha, ContentBytes: int64(len(now))}
	if document := c.replaced.Document; document != nil {
		before, now = bytes.ReplaceAll(before, []byte("\r\n"), []byte("\n")), []byte(document.Text)
		revision.Mode, revision.DocumentID, revision.DocumentRevision = toolcontract.AcceptedDocumentRevision, document.ID, document.Revision
		revision.Representation, revision.ContentSHA256, revision.ContentBytes = toolcontract.LogicalUTF8LF, digestOf(now), int64(len(now))
	}
	pin, ok := revision.SourcePin()
	if !ok || len(now) == 0 || !utf8.Valid(before) || !utf8.Valid(now) || bytes.IndexByte(now, 0) >= 0 {
		return nil, false
	}
	location, ok := tc.ResolveSourceCapture("disk:" + c.rootID + "/" + c.rel)
	if !ok {
		return nil, false
	}
	if c.StagedObject() != "" {
		pin = pin.InIndex()
	}
	shown := changedWindow(before, now)
	shown.Path, shown.Source, shown.Captured = location.DisplayPath, pin, now
	return shown, true
}

// changedWindow returns the lines of now from the first to the last that
// differs from before. Where lines are only gone, it returns those around the
// place.
func changedWindow(before, now []byte) *toolrejection.ShownSource {
	old, lines := bytes.SplitAfter(before, []byte("\n")), bytes.SplitAfter(now, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(old[len(old)-1]) == 0 {
		old = old[:len(old)-1]
	}
	first := 0
	for first < len(lines) && first < len(old) && bytes.Equal(lines[first], old[first]) {
		first++
	}
	end, oldEnd := len(lines), len(old)
	for end > first && oldEnd > first && bytes.Equal(lines[end-1], old[oldEnd-1]) {
		end, oldEnd = end-1, oldEnd-1
	}
	shown := &toolrejection.ShownSource{OnlyRemoves: end == first}
	if shown.OnlyRemoves {
		first, end = max(0, first-1), min(len(lines), end+1)
	}
	start := len(bytes.Join(lines[:first], nil))
	size, last := 0, first
	for last < end && last-first < maxShownChangeLines && (last == first || size+len(lines[last]) <= maxShownChangeBytes) {
		size += len(lines[last])
		last++
	}
	if size > maxShownChangeBytes {
		size = maxShownChangeBytes
		for size > 0 && !utf8.RuneStart(now[start+size]) {
			size--
		}
		shown.LeftOut = true
	}
	shown.FirstLine, shown.LastLine = first+1, last
	shown.LeftOut = shown.LeftOut || last < end
	shown.Start, shown.Text = start, string(now[start:start+size])
	return shown
}

// keptPath returns a quoted path that holds the content before the command, or
// nothing when the host did not keep it.
func (c *UnseenChange) keptPath(ctx context.Context, tc tools.ToolContext) string {
	history := tc.Source.History.Files
	if c.fileID == "" {
		if head, err := history.ResolveHead(ctx, tc.Identity.ProjectID, c.branch, c.rootID, c.rel); err == nil {
			c.fileID = head.FileID
		} else if gone, err := history.ResolveDeletedPath(ctx, tc.Identity.ProjectID, c.branch, c.rootID, c.rel); err == nil {
			c.fileID = gone.FileID
		}
	}
	if c.fileID == "" {
		return ""
	}
	recorded, err := history.QueryFileVersions(ctx, tc.Identity.ProjectID, c.fileID, maxVersionsSinceRead, 0)
	if err != nil {
		slog.WarnContext(ctx, "versions of a replaced file are not known", "error", err)
		return ""
	}
	for _, version := range recorded.Versions {
		if version.ContentSHA256 != c.sha {
			continue
		}
		stored, err := history.StoredVersions(ctx, tc.Identity.ProjectID, []string{version.ID})
		if err != nil || len(stored) == 0 {
			continue
		}
		path := sourcerelations.VersionPath(tc.Host.SessionOutputDir, version.ID, c.label, version.Path)
		if quoted, err := syntax.Quote(path, syntax.LangBash); err == nil && path != "" {
			return quoted
		}
	}
	return ""
}

// KnownFilesUnder names the files in a folder that the session read or changed,
// by absolute path. Only these can hold a change that it missed.
func KnownFilesUnder(ctx context.Context, tc tools.ToolContext, abs string) []string {
	branch, rootID, folder, ok := LedgerLocation(tc, abs)
	history := tc.Source.History
	if !ok || history.Files == nil || history.Reads == nil {
		return nil
	}
	if folder == "." {
		folder = ""
	}
	read, err := history.Reads.DeliveredSourcePaths(ctx, tc.Identity.SessionID, rootID, folder)
	if err != nil {
		slog.WarnContext(ctx, "files read in a folder are not known", "error", err)
	}
	changed, err := history.Files.SessionPathsUnder(ctx, tc.Identity.ProjectID, tc.Identity.SessionID, branch, rootID, folder)
	if err != nil {
		slog.WarnContext(ctx, "files changed in a folder are not known", "error", err)
	}
	paths := append(read, changed...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	for i, path := range paths {
		paths[i] = filepath.Join(abs, filepath.FromSlash(strings.TrimPrefix(strings.TrimPrefix(path, folder), "/")))
	}
	return paths
}

// PendingReports holds allowed changes between the check of a program's file
// changes and their publication, by absolute path.
type PendingReports struct {
	mu     sync.Mutex
	byPath map[string][]UnseenChange
}

// Hold keeps changes until the file at abs is published.
func (p *PendingReports) Hold(abs string, changes []UnseenChange) {
	if p == nil || len(changes) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byPath == nil {
		p.byPath = map[string][]UnseenChange{}
	}
	p.byPath[abs] = changes
}

// Report reports what the publication of the file at abs took away.
func (p *PendingReports) Report(ctx context.Context, tc tools.ToolContext, abs string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	changes := p.byPath[abs]
	delete(p.byPath, abs)
	p.mu.Unlock()
	ReportReplaced(ctx, tc, changes...)
}
