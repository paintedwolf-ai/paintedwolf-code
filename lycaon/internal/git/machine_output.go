package git

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/gitstate"
)

type numstatParser struct {
	stats       []GitDiffStatEntry
	pending     GitDiffStatEntry
	renameStage int
}

func (p *numstatParser) record(record []byte) error {
	if p.renameStage != 0 {
		path, err := gitstate.ParsePath(record)
		if err != nil {
			return err
		}
		if p.renameStage == 1 {
			p.pending.OldPath = path
			p.renameStage = 2
			return nil
		}
		p.pending.Path = path
		p.stats = append(p.stats, p.pending)
		p.renameStage = 0
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	fields := bytes.SplitN(record, []byte{'\t'}, 3)
	if len(fields) != 3 {
		return fmt.Errorf("parse git numstat: malformed record")
	}
	p.pending = GitDiffStatEntry{Insertions: parseNumstatCount(fields[0]), Deletions: parseNumstatCount(fields[1])}
	if len(fields[2]) == 0 {
		p.renameStage = 1
		return nil
	}
	path, err := gitstate.ParsePath(fields[2])
	if err != nil {
		return err
	}
	p.pending.Path = path
	p.stats = append(p.stats, p.pending)
	return nil
}

func (p *numstatParser) finish() ([]GitDiffStatEntry, error) {
	if p.renameStage != 0 {
		return nil, fmt.Errorf("parse git numstat: rename paths missing")
	}
	return p.stats, nil
}

type rawDiffEntry struct {
	oldPath   string
	path      string
	beforeOID string
	afterOID  string
}

type rawDiffParser struct {
	entries   []rawDiffEntry
	pending   rawDiffEntry
	pathStage int
}

func normalizeDiffOID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Trim(trimmed, "0") == "" {
		return ""
	}
	return trimmed
}

func (p *rawDiffParser) record(record []byte) error {
	if p.pathStage != 0 {
		parsed, err := gitstate.ParsePath(record)
		if err != nil {
			return err
		}
		if p.pathStage == 2 {
			p.pending.oldPath = parsed
			p.pathStage = 1
			return nil
		}
		p.pending.path = parsed
		p.entries = append(p.entries, p.pending)
		p.pending = rawDiffEntry{}
		p.pathStage = 0
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	if record[0] != ':' {
		return fmt.Errorf("parse git raw diff: malformed header")
	}
	fields := strings.Fields(string(record[1:]))
	if len(fields) < 5 {
		return fmt.Errorf("parse git raw diff: short header")
	}
	p.pending = rawDiffEntry{
		beforeOID: normalizeDiffOID(fields[2]),
		afterOID:  normalizeDiffOID(fields[3]),
	}
	code := fields[4]
	if strings.HasPrefix(code, "R") || strings.HasPrefix(code, "C") {
		p.pathStage = 2
	} else {
		p.pathStage = 1
	}
	return nil
}

func (p *rawDiffParser) finish() ([]rawDiffEntry, error) {
	if p.pathStage != 0 {
		return nil, fmt.Errorf("parse git raw diff: incomplete path record")
	}
	return p.entries, nil
}

func parseNumstatCount(raw []byte) int {
	if bytes.Equal(raw, []byte{'-'}) {
		return 0
	}
	n, _ := strconv.Atoi(string(raw))
	return n
}

type lastTouchParser struct {
	result    map[string]time.Time
	current   time.Time
	firstPath bool
}

func (p *lastTouchParser) record(record []byte) error {
	if len(record) == 0 {
		return nil
	}
	if record[0] == 0x1e {
		sec, err := strconv.ParseInt(string(record[1:]), 10, 64)
		if err != nil {
			return fmt.Errorf("parse git history timestamp: %w", err)
		}
		p.current = time.Unix(sec, 0).UTC()
		p.firstPath = true
		return nil
	}
	if p.firstPath && record[0] == '\n' {
		record = record[1:]
	}
	p.firstPath = false
	path, err := gitstate.ParsePath(record)
	if err != nil {
		return err
	}
	if p.result == nil {
		p.result = make(map[string]time.Time)
	}
	if _, seen := p.result[path]; !seen && !p.current.IsZero() {
		p.result[path] = p.current
	}
	return nil
}

// NamedPath reports whether a path can be shown, stored and asked for. A list
// of changes counts the files that fail it.
func NamedPath(path string) bool { return utf8.ValidString(path) }

// PathText is the path for a message.
func PathText(path string) string { return strings.ToValidUTF8(path, "\uFFFD") }
