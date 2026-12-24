package graph

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/callform"
)

// declaredPackageName extracts the grammar-parsed package name from a Java
// package_declaration or Kotlin package_header node. Both full document
// indexing and the 64 KiB header read call this function so they always agree
// on package identity (including combining marks, annotations, and escaped
// Kotlin identifiers).
func declaredPackageName(nodes []Node, text string, idx int) (string, bool) {
	if idx < 0 || idx >= len(nodes) {
		return "", false
	}
	n := nodes[idx]
	if n.Kind != "package_declaration" && n.Kind != "package_header" {
		return "", false
	}
	if n.Start < 0 || n.Start >= n.End || n.End > len(text) {
		return "", false
	}
	nameIdx := -1
	for i := idx + 1; i < len(nodes) && nodes[i].Start < n.End; i++ {
		child := nodes[i]
		if child.Damage&callform.Lost != 0 {
			return "", false
		}
		if child.Parent != idx {
			continue
		}
		if child.Kind == "identifier" || child.Kind == "scoped_identifier" {
			if nameIdx >= 0 {
				return "", false
			}
			nameIdx = i
		}
	}
	if nameIdx < 0 {
		return "", false
	}
	c := nodes[nameIdx]
	if c.Start < n.Start || c.Start >= c.End || c.End > n.End {
		return "", false
	}
	pkg := strings.TrimSpace(text[c.Start:c.End])
	if pkg == "" {
		return "", false
	}
	return pkg, true
}

// headerPackage parses at most MaxHeaderBytes of a left-out Java or Kotlin
// file through HeaderView.Header (never Read), charged as a 64 KiB parse.
// It returns (pkg, true, nil) only when exactly one clean top-level package
// clause and its terminating token lie wholly inside the window.
func (s *Source) headerPackage(ctx context.Context, f File) (string, bool, error) {
	if !HeaderLanguage(f.Lang) {
		return "", false, nil
	}
	if err := s.valid(ctx); err != nil {
		return "", false, err
	}
	hv, ok := s.view.(HeaderView)
	if !ok {
		return "", false, nil
	}
	var data []byte
	var unread bool
	a, done, err := s.cache.reserveProjection(ctx, s.id.RootID, MaxHeaderBytes, s.transient, func() (err error) {
		data, err = hv.Header(ctx, f)
		unread = err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrRevoked)
		return err
	})
	if err != nil {
		if unread || errors.Is(err, ErrLimit) || errors.Is(err, ErrSourceChanged) {
			return "", false, nil
		}
		return "", false, err
	}
	defer done()
	if len(data) > MaxHeaderBytes {
		data = data[:MaxHeaderBytes]
	}
	if len(data) == 0 {
		return "", false, nil
	}
	headerFile := f
	headerFile.Size = int64(len(data))
	parseCtx := context.WithValue(ctx, projectionKey{}, a)
	syn, err := s.parser.Parse(parseCtx, headerFile, data)
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	if s.parser.Version() != s.version {
		return "", false, ErrRevoked
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", false, err
		}
		return "", false, nil
	}
	if err := AdmitSyntax(parseCtx, len(syn.Nodes)); err != nil {
		if errors.Is(err, ErrLimit) {
			return "", false, nil
		}
		return "", false, err
	}
	pkg, known := HeaderPackage(f.Lang, data, syn)
	return pkg, known, nil
}

// HeaderLanguage reports whether a file declares its package before all else.
func HeaderLanguage(lang string) bool { return moduleIdentityOf(lang) == headerPackage }

// HeaderPackage is the package that the text of a Java or Kotlin file declares
// before anything a parser could not read.
func HeaderPackage(lang string, data []byte, syn Syntax) (string, bool) {
	if !HeaderLanguage(lang) {
		return "", false
	}
	wantKind := "package_declaration"
	if lang == "kotlin" {
		wantKind = "package_header"
	}
	pkgIdx := -1
	for i, n := range syn.Nodes {
		if n.Kind != wantKind {
			continue
		}
		if pkgIdx >= 0 || n.Parent != 0 {
			return "", false
		}
		pkgIdx = i
	}
	if pkgIdx < 0 {
		return "", false
	}
	n := syn.Nodes[pkgIdx]
	if n.Start < 0 || n.Start >= n.End || n.End > len(data) {
		return "", false
	}
	termEnd, ok := headerTerminatorEnd(lang, data, n)
	if !ok || termEnd > len(data) || !utf8.Valid(data[:termEnd]) {
		return "", false
	}
	// Reject any syntax error at or before the package clause's terminator,
	// and any unexpected top-level sibling or non-trivia gap before the clause.
	cursor := 0
	for i, node := range syn.Nodes {
		if node.Damage&callform.Lost != 0 && node.Start < termEnd {
			return "", false
		}
		if i > 0 && node.Parent == 0 && node.Start < n.Start {
			if lang != "kotlin" || !has("file_annotation shebang_line", node.Kind) {
				return "", false
			}
			if skipHeaderTrivia(data[:node.Start], cursor, true) != node.Start {
				return "", false
			}
			cursor = node.End
		}
	}
	if skipHeaderTrivia(data[:n.Start], cursor, true) != n.Start {
		return "", false
	}
	return declaredPackageName(syn.Nodes, string(data), pkgIdx)
}

func headerTerminatorEnd(lang string, data []byte, n Node) (int, bool) {
	if n.End > n.Start && data[n.End-1] == ';' {
		return n.End, true
	}
	pos := n.End
	if lang == "java" {
		pos = skipHeaderTrivia(data, pos, true)
		if pos < len(data) && data[pos] == ';' {
			return pos + 1, true
		}
		return 0, false
	}
	// Kotlin: terminated by ';', '\n', or '\r' inside the window.
	pos = skipHeaderTrivia(data, pos, false)
	if pos < len(data) && (data[pos] == ';' || data[pos] == '\n' || data[pos] == '\r') {
		return pos + 1, true
	}
	return 0, false
}

func skipHeaderTrivia(data []byte, pos int, allowNewline bool) int {
	for pos < len(data) {
		b := data[pos]
		if b == ' ' || b == '\t' || b == '\f' || (allowNewline && (b == '\n' || b == '\r')) {
			pos++
			continue
		}
		if b == '/' && pos+1 < len(data) && data[pos+1] == '/' {
			pos += 2
			for pos < len(data) && data[pos] != '\n' && data[pos] != '\r' {
				pos++
			}
			if !allowNewline {
				return pos
			}
			continue
		}
		if b == '/' && pos+1 < len(data) && data[pos+1] == '*' {
			end := pos + 2
			depth := 1
			for end+1 < len(data) && depth > 0 {
				if data[end] == '/' && data[end+1] == '*' {
					depth++
					end += 2
					continue
				}
				if data[end] == '*' && data[end+1] == '/' {
					depth--
					end += 2
					continue
				}
				end++
			}
			if depth > 0 {
				return len(data)
			}
			pos = end
			continue
		}
		break
	}
	return pos
}
