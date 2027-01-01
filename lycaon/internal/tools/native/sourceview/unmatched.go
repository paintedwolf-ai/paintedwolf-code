package sourceview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxVersionsSinceRead bounds the search for the version that was last read.
const maxVersionsSinceRead = 100

// TextDigest hashes a file's bytes as they are stored and as an open document
// holds them, with LF line ends.
type TextDigest struct {
	stored, lines hash.Hash
	carriage      bool
}

func NewTextDigest() *TextDigest {
	return &TextDigest{stored: sha256.New(), lines: sha256.New()}
}

func (d *TextDigest) Write(p []byte) (int, error) {
	_, _ = d.stored.Write(p)
	rest := p
	if d.carriage && len(rest) > 0 {
		if rest[0] != '\n' {
			_, _ = d.lines.Write([]byte{'\r'})
		}
		d.carriage = false
	}
	if n := len(rest); n > 0 && rest[n-1] == '\r' {
		d.carriage, rest = true, rest[:n-1]
	}
	_, _ = d.lines.Write(bytes.ReplaceAll(rest, []byte("\r\n"), []byte{'\n'}))
	return len(p), nil
}

// Sum returns the digest of the stored bytes.
func (d *TextDigest) Sum() string { return hex.EncodeToString(d.stored.Sum(nil)) }

func (d *TextDigest) matches(pin toolcontract.SourcePin) bool {
	if pin.Representation != toolcontract.LogicalUTF8LF || d.carriage {
		return pin.SHA256 == d.Sum()
	}
	return pin.SHA256 == d.Sum() || pin.SHA256 == hex.EncodeToString(d.lines.Sum(nil))
}

// Unmatched is a file in which an edit did not find the text it searched for,
// and what was known of it then.
type Unmatched struct {
	display string
	standing
	extent Extent
	// Rewritten is set when the edit changed the file in another way.
	Rewritten bool
}

// Extent is what an edit's searches saw of a file. Its zero value is all of
// the file as it was.
type Extent struct {
	// Part is set when a search saw only some of the lines.
	Part bool
	// Reworked is set when a search saw text that the edit had changed first.
	Reworked bool
}

// standing is how a file's content stands to the session's last reading.
type standing struct {
	read, changed bool
	authors       []authorship
}

// Searched returns an unmatched file whose searched content is in digest. Call
// it before the edit writes the file: that write is no change since the reading.
func Searched(ctx context.Context, tc tools.ToolContext, abs, display string, digest *TextDigest, extent Extent) Unmatched {
	file := Unmatched{display: display, extent: extent}
	pin, read := lastRead(ctx, tc, abs)
	file.read = read
	if read && !digest.matches(pin) {
		file.changed = true
		file.authors = changesSince(ctx, tc, abs, pin)
	}
	return file
}

// SearchedText is Searched for content that is held whole.
func SearchedText(ctx context.Context, tc tools.ToolContext, abs, display string, content []byte, extent Extent) Unmatched {
	digest := NewTextDigest()
	_, _ = digest.Write(content)
	return Searched(ctx, tc, abs, display, digest, extent)
}

// ReportUnmatched records that an edit matched nothing in the files, and what
// is known of each since the session last read it.
func ReportUnmatched(tc tools.ToolContext, files ...Unmatched) {
	if len(files) == 0 || tc.Effects.Out == nil {
		return
	}
	tc.Effects.Out.Facts = tc.Effects.Out.Facts.WithFeedback(policycode.EditDidNotMatch, UnmatchedFacts(files...),
		&api.FeedbackSubject{Kind: "path", ID: files[0].display})
}

// UnmatchedFacts sorts the files by what was searched in them and by how they
// stand to the session's last reading.
func UnmatchedFacts(files ...Unmatched) map[string]any {
	facts := map[string]any{}
	add := func(key, value string) {
		values, _ := facts[key].([]string)
		if !slices.Contains(values, value) {
			facts[key] = append(values, value)
		}
	}
	for _, file := range files {
		if file.extent == (Extent{}) {
			add("searched_all", file.display)
		}
		if file.extent.Part {
			add("searched_part", file.display)
		}
		if file.extent.Reworked {
			add("searched_reworked_text", file.display)
		}
		if file.Rewritten {
			add("changed_by_this_edit", file.display)
		}
		switch {
		case !file.read:
			add("read_not_recorded", file.display)
		case !file.changed:
			add("unchanged_since_read", file.display)
			if file.extent == (Extent{}) && !file.Rewritten {
				add("searched_text_differs", file.display)
			}
		default:
			add("changed_since_read", file.display)
			for _, change := range file.authors {
				switch change.class {
				case sourceledger.ActorUser:
					add("changed_by_person", file.display)
				case sourceledger.ActorAgent:
					add("changed_by_agents", file.display)
					add("changing_agents", change.agent)
				case sourceledger.ActorYou:
					add("changed_by_self", file.display)
				case sourceledger.ActorExternal:
					add("changed_by_programs", file.display)
				case sourceledger.ActorUnknown, sourceledger.ActorMixed:
				}
			}
		}
	}
	return facts
}

func lastRead(ctx context.Context, tc tools.ToolContext, abs string) (toolcontract.SourcePin, bool) {
	_, rootID, rel, ok := LedgerLocation(tc, abs)
	if !ok || tc.Source.History.Reads == nil {
		return toolcontract.SourcePin{}, false
	}
	pin, read, err := tc.Source.History.Reads.LastDeliveredSource(ctx, tc.Identity.SessionID, rootID, rel)
	if err != nil {
		slog.WarnContext(ctx, "last reading of an unmatched file is not known", "error", err)
		return toolcontract.SourcePin{}, false
	}
	return pin, read
}

type authorship struct {
	class sourceledger.ActorClass
	agent string
}

// changesSince names who made the versions after the one that was read. It
// names nobody when the history does not hold that version.
func changesSince(ctx context.Context, tc tools.ToolContext, abs string, pin toolcontract.SourcePin) []authorship {
	branch, rootID, rel, ok := LedgerLocation(tc, abs)
	history := tc.Source.History.Files
	if !ok || history == nil {
		return nil
	}
	head, err := history.ResolveHead(ctx, tc.Identity.ProjectID, branch, rootID, rel)
	if err != nil {
		if !errors.Is(err, sourceledger.ErrHistoryNotFound) {
			slog.WarnContext(ctx, "history of an unmatched file is not known", "error", err)
		}
		return nil
	}
	recorded, err := history.QueryFileVersions(ctx, tc.Identity.ProjectID, head.FileID, maxVersionsSinceRead, 0)
	if err != nil {
		slog.WarnContext(ctx, "versions of an unmatched file are not known", "error", err)
		return nil
	}
	var authors []authorship
	for _, version := range recorded.Versions {
		if version.ContentSHA256 == pin.SHA256 {
			return authors
		}
		if version.BranchID != branch {
			continue
		}
		authors = append(authors, versionAuthors(version, tc.Identity.SessionID)...)
	}
	return nil
}

func versionAuthors(version sourceledger.Version, viewer string) []authorship {
	contributors := version.Contributors
	if len(contributors) == 0 {
		contributors = []sourceledger.Contributor{{Origin: version.Origin, SessionID: version.SessionID, JobID: version.JobID, ActorLabel: version.ActorLabel}}
	}
	authors := make([]authorship, 0, len(contributors))
	for _, c := range contributors {
		authors = append(authors, authorship{class: sourceledger.ClassifyActor(c.Origin, c.SessionID, viewer), agent: sourceledger.ActorDetail(c.ActorLabel, c.JobID)})
	}
	return authors
}
