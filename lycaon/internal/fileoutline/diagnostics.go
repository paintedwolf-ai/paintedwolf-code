package fileoutline

import (
	"errors"

	"github.com/lycaon/lycaon/internal/repomap"
)

// DefinitionError distinguishes unavailable analysis from an empty outline.
func (r Result) DefinitionError() error {
	if r.ParseFailure != nil {
		if r.ParseFailure.Incomplete() {
			return errors.Join(repomap.ErrDefinitionIncomplete, r.ParseFailure)
		}
		return errors.Join(repomap.ErrDefinitionUnavailable, r.ParseFailure)
	}
	if r.Diagnostics == nil {
		return nil
	}
	if r.Diagnostics.SkipReasons.ParseIncomplete != 0 {
		return repomap.ErrDefinitionIncomplete
	}
	if r.Diagnostics.SkipReasons.ParseFailed != 0 {
		return repomap.ErrDefinitionUnavailable
	}
	return nil
}

// SymbolsComplete reports whether Symbols holds every declaration of the file.
// Names found by pattern alone are guesses, so nobody knows how many there are.
func (r Result) SymbolsComplete() bool {
	if r.DefinitionError() != nil {
		return false
	}
	switch r.Source {
	case "tree_sitter", "markdown", "diff":
		return true
	case "regex":
		// A grammar read the file and found nothing to declare.
		return r.Diagnostics != nil && r.Diagnostics.SkipReasons.NoTags != 0 && len(r.Symbols) == 0
	default:
		return false
	}
}

func outlineDiagnostics(source string, skip repomap.SkipStats) *repomap.Diagnostics {
	if source == "tree_sitter" || source == "markdown" {
		return nil
	}
	return &repomap.Diagnostics{
		SkipReasons: skip,
	}
}
