package sourcecatalog

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/litprefilter"
)

// Mention says whether a file's text holds a word.
type Mention uint8

const (
	// MentionUnknown is a text that was not read.
	MentionUnknown Mention = iota
	MentionAbsent
	// MentionPossible is the most the literal index can say for a word.
	MentionPossible
	MentionPresent
)

// MentionQuery asks which files of a root hold a word in any case.
type MentionQuery struct {
	Root, Word string
	// Entry returns the listed file at path. It is false for a text that
	// differs from the disk, which the literal index does not know.
	Entry func(path string) (Entry, bool)
	// Read returns the text at path as the asker sees it.
	Read func(path string) (string, error)
}

const mentionWorkers = 8

// IndexedMentions answers from the literal index and reads no text. A file
// that changed after the index read it is unknown.
func (c *LiteralSearch) IndexedMentions(ctx context.Context, query MentionQuery, paths []string) ([]Mention, error) {
	return query.each(ctx, paths, func(path string, need litprefilter.Requirement) Mention {
		return c.indexedMention(query, path, need)
	})
}

// Mentions reads every text that the literal index cannot rule out. A file
// that cannot be read is unknown.
func (c *LiteralSearch) Mentions(ctx context.Context, query MentionQuery, paths []string) ([]Mention, error) {
	word := strings.ToLower(query.Word)
	return query.each(ctx, paths, func(path string, need litprefilter.Requirement) Mention {
		if c.indexedMention(query, path, need) == MentionAbsent {
			return MentionAbsent
		}
		text, err := query.Read(path)
		switch {
		case err != nil:
			return MentionUnknown
		case strings.Contains(strings.ToLower(text), word):
			return MentionPresent
		default:
			return MentionAbsent
		}
	})
}

func (c *LiteralSearch) indexedMention(query MentionQuery, path string, need litprefilter.Requirement) Mention {
	entry, listed := query.Entry(path)
	if !listed || entry.IsDir {
		return MentionUnknown
	}
	version := c.cache.versionOf(query.Root, entry)
	if version.Known && version.Links > 0 && version.Size == 0 {
		return MentionAbsent
	}
	cached, known := c.cache.cachedVersion(query.Root, entry, version)
	switch {
	case !known || cached.unavailable:
		return MentionUnknown
	case cached.searchable && !cached.bloom.admitsRequirement(need):
		return MentionAbsent
	default:
		return MentionPossible
	}
}

func (q MentionQuery) each(ctx context.Context, paths []string, ask func(string, litprefilter.Requirement) Mention) ([]Mention, error) {
	need := litprefilter.Requirement{Clauses: []litprefilter.Clause{{{Bytes: []byte(q.Word), Fold: true}}}}
	out := make([]Mention, len(paths))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(len(paths), mentionWorkers) {
		wg.Go(func() {
			for i := range next {
				if ctx.Err() == nil {
					out[i] = ask(paths[i], need)
				}
			}
		})
	}
	for i := range paths {
		next <- i
	}
	close(next)
	wg.Wait()
	return out, ctx.Err()
}
