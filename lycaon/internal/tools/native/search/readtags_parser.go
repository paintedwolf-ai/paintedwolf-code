package search

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

type tagSortType int

const (
	tagUnsorted   tagSortType = 0
	tagSorted     tagSortType = 1
	tagFoldSorted tagSortType = 2
)

type tagExtField struct {
	Key   string
	Value string
}

type tagEntry struct {
	Name              string
	File              string
	AddressPattern    string
	AddressLine       int64
	HasNumericAddress bool
	Kind              string
	FileScope         bool
	Fields            []tagExtField
	IsPseudo          bool
	RawPseudo         string
}

type parsedTagFile struct {
	Format     int
	Sort       tagSortType
	ProcCwd    string
	PseudoTags []tagEntry
	Tags       []tagEntry
}

const defaultReadtagsMaxInputBytes int64 = 64 << 20

// parseTagsReader decodes a Universal Ctags tags stream within maxBytes,
// metering parsed tag entries against reserve before growth when non-nil.
func parseTagsReader(ctx context.Context, r io.Reader, maxBytes int64, reserve func(int64) error) (*parsedTagFile, error) {
	if maxBytes <= 0 {
		maxBytes = defaultReadtagsMaxInputBytes
	}
	pf := &parsedTagFile{
		Format: 1,
		Sort:   tagUnsorted,
	}
	br := bufio.NewReaderSize(r, 32*1024)
	var totalBytes int64
	var lineNum int64

	for {
		if lineNum&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		line, err := readBoundedLine(br, maxBytes-totalBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) == 0 {
					break
				}
			} else if errors.Is(err, errReadtagsInputLimit) {
				return nil, tools.CommandLimitExceeded("readtags_input_bytes", maxBytes, totalBytes+int64(len(line))+1)
			} else {
				return nil, err
			}
		}
		totalBytes += int64(len(line))
		if totalBytes > maxBytes {
			return nil, tools.CommandLimitExceeded("readtags_input_bytes", maxBytes, totalBytes)
		}
		lineNum++
		trimmed := trimLineEnding(line)
		if len(trimmed) == 0 {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		if strings.HasPrefix(trimmed, "!_TAG_") {
			pt := parsePseudoTagLine(trimmed)
			switch pt.Name {
			case "!_TAG_FILE_FORMAT":
				if n, convErr := strconv.Atoi(strings.TrimSpace(pt.File)); convErr == nil && (n == 1 || n == 2) {
					pf.Format = n
				}
			case "!_TAG_FILE_SORTED":
				if n, convErr := strconv.Atoi(strings.TrimSpace(pt.File)); convErr == nil {
					switch n {
					case 0:
						pf.Sort = tagUnsorted
					case 1:
						pf.Sort = tagSorted
					case 2:
						pf.Sort = tagFoldSorted
					}
				}
			case "!_TAG_PROC_CWD":
				pf.ProcCwd = pt.File
			}
			if reserve != nil {
				if err := reserve(tagEntryBytes(pt)); err != nil {
					return nil, err
				}
			}
			pf.PseudoTags = append(pf.PseudoTags, pt)
		} else {
			entry, parseErr := parseTagLine(trimmed, pf.Format)
			if parseErr != nil {
				return nil, fmt.Errorf("line %d: %w", lineNum, parseErr)
			}
			if reserve != nil {
				if err := reserve(tagEntryBytes(entry)); err != nil {
					return nil, err
				}
			}
			pf.Tags = append(pf.Tags, entry)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return pf, nil
}

var errReadtagsInputLimit = errors.New("readtags input byte limit exceeded")

func readBoundedLine(br *bufio.Reader, remaining int64) (string, error) {
	if remaining <= 0 {
		if _, err := br.Peek(1); errors.Is(err, io.EOF) {
			return "", io.EOF
		}
		return "", errReadtagsInputLimit
	}
	var buf strings.Builder
	for {
		frag, err := br.ReadSlice('\n')
		if int64(buf.Len()+len(frag)) > remaining {
			return buf.String(), errReadtagsInputLimit
		}
		buf.Write(frag)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf.String(), err
	}
}

func trimLineEnding(line string) string {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	return line
}

func parsePseudoTagLine(line string) tagEntry {
	entry := tagEntry{
		IsPseudo:  true,
		RawPseudo: line,
	}
	t1 := strings.IndexByte(line, '\t')
	if t1 < 0 {
		entry.Name = line
		return entry
	}
	entry.Name = line[:t1]
	rest := line[t1+1:]
	t2 := strings.IndexByte(rest, '\t')
	if t2 < 0 {
		entry.File = rest
		return entry
	}
	entry.File = rest[:t2]
	entry.AddressPattern = rest[t2+1:]
	return entry
}

func parseTagLine(line string, format int) (tagEntry, error) {
	t1 := strings.IndexByte(line, '\t')
	if t1 < 0 {
		return tagEntry{}, errors.New("malformed tag line: missing tab separator")
	}
	rawName := line[:t1]
	rest := line[t1+1:]
	t2 := strings.IndexByte(rest, '\t')
	if t2 < 0 {
		return tagEntry{}, errors.New("malformed tag line: missing file separator")
	}
	rawFile := rest[:t2]
	exAndExt := rest[t2+1:]

	exPart, extPart, hasExt := splitExAndExtension(exAndExt)
	unescape := format >= 2 || hasExt

	entry := tagEntry{
		Name: rawName,
		File: rawFile,
	}
	if unescape {
		entry.Name = unescapeTagValue(rawName)
	}

	if n, err := strconv.ParseInt(exPart, 10, 64); err == nil && n > 0 {
		entry.AddressLine = n
		entry.HasNumericAddress = true
	} else {
		entry.AddressPattern = exPart
	}

	if hasExt && extPart != "" {
		fields := strings.Split(extPart, "\t")
		for i, raw := range fields {
			if raw == "" {
				continue
			}
			colon := strings.IndexByte(raw, ':')
			if colon < 0 {
				if i == 0 && entry.Kind == "" {
					entry.Kind = raw
				}
				continue
			}
			key := raw[:colon]
			val := raw[colon+1:]
			if unescape {
				val = unescapeTagValue(val)
			}
			switch key {
			case "kind":
				entry.Kind = val
			case "file":
				if val == "" {
					entry.FileScope = true
				} else {
					entry.Fields = append(entry.Fields, tagExtField{Key: key, Value: val})
				}
			case "line":
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					entry.AddressLine = n
				}
			default:
				entry.Fields = append(entry.Fields, tagExtField{Key: key, Value: val})
			}
		}
	}
	return entry, nil
}

// splitExAndExtension splits the EX command from optional ;"\t<fields> suffix.
func splitExAndExtension(s string) (exPart, extPart string, hasExt bool) {
	if len(s) == 0 {
		return "", "", false
	}
	if s[0] == '/' || s[0] == '?' {
		delim := s[0]
		for i := 1; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == delim {
				after := s[i+1:]
				if strings.HasPrefix(after, ";\"") {
					ext := after[2:]
					if strings.HasPrefix(ext, "\t") {
						return s[:i+1], ext[1:], true
					}
					if ext == "" {
						return s[:i+1], "", true
					}
				}
				break
			}
		}
	}
	if idx := strings.Index(s, ";\"\t"); idx >= 0 {
		return s[:idx], s[idx+3:], true
	}
	if strings.HasSuffix(s, ";\"") {
		return s[:len(s)-2], "", true
	}
	return s, "", false
}

// unescapeTagValue decodes Universal Ctags tags(5) escape sequences.
func unescapeTagValue(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		case '\\':
			b.WriteByte('\\')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'v':
			b.WriteByte('\v')
		case 'f':
			b.WriteByte('\f')
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 2
					continue
				}
			}
			b.WriteString(`\x`)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// escapeTagValue encodes Universal Ctags tags(5) escape sequences for -E output.
func escapeTagValue(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' || c < 0x20 || c == 0x7f {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

// escapeTagFilePath escapes control bytes in file paths for -E without
// double-escaping existing literal backslashes in concrete input paths.
func escapeTagFilePath(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		case '\n':
			b.WriteString(`\n`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	return b.String()
}

// canonicalizeTagInput applies -C (--canonicalize-input) or -A (--absolute-input).
func canonicalizeTagInput(input, procCwd string, absolute bool) string {
	p := input
	if absolute && !strings.HasPrefix(p, "/") && procCwd != "" {
		p = strings.TrimRight(procCwd, "/") + "/" + p
	}
	cleaned := path.Clean(p)
	return cleaned
}

// estimateTagLineBytes returns a conservative upper bound on the formatted line
// length so ProgramMemory is charged before allocating the strings.Builder.
func estimateTagLineBytes(e tagEntry, extFields, lineNumber, escape bool) int64 {
	scale := int64(1)
	if escape {
		scale = 2
	}
	n := int64(len(e.Name)+len(e.File))*scale + 24
	if !e.HasNumericAddress {
		n += int64(len(e.AddressPattern))
	}
	if extFields {
		n += 4
		if e.Kind != "" {
			n += 6 + int64(len(e.Kind))*scale
		}
		if e.FileScope {
			n += 6
		}
		if lineNumber && e.AddressLine > 0 {
			n += 28
		}
		for _, f := range e.Fields {
			n += 2 + int64(len(f.Key)) + int64(len(f.Value))*scale
		}
	}
	return n
}

// formatTagLine formats one regular tag entry according to -e, -n, -E.
func formatTagLine(e tagEntry, extFields, lineNumber, escape bool) string {
	var b strings.Builder
	name := e.Name
	file := e.File
	if escape {
		name = escapeTagValue(name)
		file = escapeTagFilePath(file)
	}
	b.WriteString(name)
	b.WriteByte('\t')
	b.WriteString(file)
	b.WriteByte('\t')
	if e.HasNumericAddress {
		b.WriteString(strconv.FormatInt(e.AddressLine, 10))
	} else {
		b.WriteString(e.AddressPattern)
	}
	if extFields {
		b.WriteString(";\"")
		if e.Kind != "" {
			b.WriteString("\tkind:")
			if escape {
				b.WriteString(escapeTagValue(e.Kind))
			} else {
				b.WriteString(e.Kind)
			}
		}
		if e.FileScope {
			b.WriteString("\tfile:")
		}
		if lineNumber && e.AddressLine > 0 {
			b.WriteString("\tline:")
			b.WriteString(strconv.FormatInt(e.AddressLine, 10))
		}
		for _, f := range e.Fields {
			b.WriteByte('\t')
			b.WriteString(f.Key)
			b.WriteByte(':')
			if escape {
				b.WriteString(escapeTagValue(f.Value))
			} else {
				b.WriteString(f.Value)
			}
		}
	}
	b.WriteByte('\n')
	return b.String()
}

// foldASCIIUpper converts ASCII a-z to A-Z, matching tags(5) foldcase order.
func foldASCIIUpper(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteByte(c - 'a' + 'A')
		} else if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

// compareTagQuery compares entryName against query for binary search under
// prefix and icase flags. Returns 0 on match, <0 if entryName < query, >0 if entryName > query.
func compareTagQuery(entryName, query string, prefix, icase bool) int {
	a, b := entryName, query
	if icase {
		a = foldASCIIUpper(a)
		b = foldASCIIUpper(b)
	}
	if prefix {
		if len(a) >= len(b) {
			return strings.Compare(a[:len(b)], b)
		}
		return strings.Compare(a, b)
	}
	return strings.Compare(a, b)
}

// lookupTagsByName selects tags matching query using upstream readtags sort-order
// semantics: binary search when (sort==sorted && !icase) or (sort==foldcase && icase),
// and linear scan otherwise.
func lookupTagsByName(tags []tagEntry, sortMode tagSortType, query string, prefix, icase bool, emit func(tagEntry) error) error {
	useBinary := (sortMode == tagSorted && !icase) || (sortMode == tagFoldSorted && icase)
	if !useBinary {
		for _, e := range tags {
			if matchTagName(e.Name, query, prefix, icase) {
				if err := emit(e); err != nil {
					return err
				}
			}
		}
		return nil
	}

	lo, hi := 0, len(tags)-1
	found := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		cmp := compareTagQuery(tags[mid].Name, query, prefix, icase)
		switch {
		case cmp < 0:
			lo = mid + 1
		case cmp > 0:
			hi = mid - 1
		default:
			found = mid
			lo = hi + 1
		}
	}
	if found < 0 {
		return nil
	}
	start := found
	for start > 0 && matchTagName(tags[start-1].Name, query, prefix, icase) {
		start--
	}
	end := found + 1
	for end < len(tags) && matchTagName(tags[end].Name, query, prefix, icase) {
		end++
	}
	for i := start; i < end; i++ {
		if err := emit(tags[i]); err != nil {
			return err
		}
	}
	return nil
}

// matchTagName checks whether entryName matches query under prefix and icase flags.
func matchTagName(entryName, query string, prefix, icase bool) bool {
	if icase {
		en := strings.ToLower(entryName)
		qn := strings.ToLower(query)
		if prefix {
			return strings.HasPrefix(en, qn)
		}
		return en == qn
	}
	if prefix {
		return strings.HasPrefix(entryName, query)
	}
	return entryName == query
}

func tagEntryField(e tagEntry, key string) (string, bool) {
	switch key {
	case "kind":
		if e.Kind != "" {
			return e.Kind, true
		}
		return "", false
	case "line":
		if e.AddressLine > 0 {
			return strconv.FormatInt(e.AddressLine, 10), true
		}
		return "", false
	case "file":
		if e.FileScope {
			return "", true
		}
		return "", false
	}
	for _, f := range e.Fields {
		if f.Key == key {
			return f.Value, true
		}
	}
	return "", false
}

// knownScopeKeys lists standard extension field keys that are NOT scope shorthands.
var nonScopeFieldKeys = map[string]bool{
	"kind": true, "line": true, "file": true, "access": true, "end": true,
	"extras": true, "inherits": true, "implementation": true, "language": true,
	"nth": true, "roles": true, "signature": true, "typeref": true, "xpath": true,
	"scope": true,
}

func tagEntryScope(e tagEntry) (kind, name string, ok bool) {
	if v, found := tagEntryField(e, "scope"); found {
		if k, n, has := strings.Cut(v, ":"); has {
			return k, n, true
		}
		return "", v, true
	}
	for _, f := range e.Fields {
		if !nonScopeFieldKeys[f.Key] {
			return f.Key, f.Value, true
		}
	}
	return "", "", false
}

func tagEntryTyperef(e tagEntry) (kind, name string, ok bool) {
	v, found := tagEntryField(e, "typeref")
	if !found {
		return "", "", false
	}
	if k, n, has := strings.Cut(v, ":"); has {
		return k, n, true
	}
	return "", v, true
}
