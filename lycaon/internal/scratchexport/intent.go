package scratchexport

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// intentState tracks the durable lifecycle of one host-owned publication intent.
type intentState string

const (
	intentStaging   intentState = "staging"
	intentReady     intentState = "ready"
	intentPublished intentState = "published"
	intentFailed    intentState = "failed"
)

// PublicationIntent records one export between its first staged byte and its
// recorded outcome. Its file name is derived from the destination and the
// invocation, so either finds it without reading other intents.
type PublicationIntent struct {
	SessionID         string                   `json:"session_id"`
	InvocationID      string                   `json:"invocation_id"`
	DestRel           string                   `json:"dest_rel"`
	DisplayPath       string                   `json:"display_path"`
	StagedIdentity    string                   `json:"staged_identity,omitempty"`
	Format            Format                   `json:"format"`
	Bytes             int64                    `json:"bytes"`
	SHA256            string                   `json:"sha256,omitempty"`
	Complete          bool                     `json:"complete"`
	Lines             *int64                   `json:"lines,omitempty"`
	Rows              *int64                   `json:"rows,omitempty"`
	OriginalTotal     *int64                   `json:"original_total,omitempty"`
	ProducerTruncated bool                     `json:"producer_truncated,omitempty"`
	ExportTruncated   bool                     `json:"export_truncated,omitempty"`
	Continuation      any                      `json:"continuation,omitempty"`
	Origin            OriginInput              `json:"origin"`
	State             intentState              `json:"state"`
	// Renamed marks a failed intent whose file may be at the destination, so
	// its origin still governs whatever is there.
	Renamed       bool     `json:"renamed,omitempty"`
	Receipt       *Receipt `json:"receipt,omitempty"`
	ResponseBody  string   `json:"response_body,omitempty"`
	FailureCode   string   `json:"failure_code,omitempty"`
	FailureDetail string   `json:"failure_detail,omitempty"`
}

func shortHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

func intentPrefix(destRel string) string { return shortHash(destRel) + "." }

func intentSuffix(sessionID, invocationID string) string {
	return "." + shortHash(sessionID, invocationID) + ".json"
}

func (i PublicationIntent) id() string {
	return intentPrefix(i.DestRel) + shortHash(i.SessionID, i.InvocationID)
}

func (i PublicationIntent) recordRel() string { return intentsSubdir + "/" + i.id() + ".json" }

// stagedRel is the private staging path that belongs to this intent alone.
func (i PublicationIntent) stagedRel() string { return stageSubdir + "/" + i.id() + ".tmp" }

// governs reports whether the file at the destination may be this export's.
func (i PublicationIntent) governs() bool {
	return i.State == intentReady || i.State == intentPublished || (i.State == intentFailed && i.Renamed)
}

func (i PublicationIntent) write(metaRoot string) error {
	return writeRecord(metaRoot, i.recordRel(), i, false)
}

func (i PublicationIntent) remove(metaRoot string) error {
	return removeRecord(metaRoot, i.recordRel())
}

func readIntent(metaRoot, name string) (PublicationIntent, bool, error) {
	var intent PublicationIntent
	found, err := readRecord(metaRoot, intentsSubdir+"/"+name, &intent)
	if err != nil {
		return PublicationIntent{}, false, fmt.Errorf("export intent %s: %w", name, err)
	}
	if found && intent.id()+".json" != name {
		return PublicationIntent{}, false, fmt.Errorf("export intent %s: %w", name, errRecordUnreadable)
	}
	return intent, found, nil
}

// intentNames lists the recorded intents whose names match, in name order.
func intentNames(metaRoot string, match func(name string) bool) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(metaRoot, intentsSubdir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if name := entry.Name(); !entry.IsDir() && strings.HasSuffix(name, ".json") && match(name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// readIntents loads the matching intents. One removed since the listing was
// settled, and its records already say what it did.
func readIntents(metaRoot string, match func(name string) bool) ([]PublicationIntent, error) {
	names, err := intentNames(metaRoot, match)
	if err != nil {
		return nil, err
	}
	var intents []PublicationIntent
	for _, name := range names {
		intent, found, err := readIntent(metaRoot, name)
		if err != nil {
			return nil, err
		}
		if found {
			intents = append(intents, intent)
		}
	}
	return intents, nil
}

func findIntentForOccurrence(metaRoot, sessionID, invocationID string) (PublicationIntent, bool, error) {
	suffix := intentSuffix(sessionID, invocationID)
	intents, err := readIntents(metaRoot, func(name string) bool { return strings.HasSuffix(name, suffix) })
	if err != nil || len(intents) == 0 {
		return PublicationIntent{}, false, err
	}
	return intents[0], true, nil
}

func intentsForDest(metaRoot, sessionID, destRel string) ([]PublicationIntent, error) {
	prefix := intentPrefix(destRel)
	intents, err := readIntents(metaRoot, func(name string) bool { return strings.HasPrefix(name, prefix) })
	if err != nil {
		return nil, err
	}
	var governing []PublicationIntent
	for _, intent := range intents {
		if intent.SessionID == sessionID && intent.governs() {
			governing = append(governing, intent)
		}
	}
	return governing, nil
}
