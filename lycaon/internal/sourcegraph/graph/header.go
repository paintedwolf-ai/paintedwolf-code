package graph

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// headerPackage parses at most MaxHeaderBytes of a left-out Java or Kotlin
// file through HeaderView.Header (never Read), charged as a 64 KiB parse.
// It returns (pkg, true, nil) only when exactly one clean top-level package
// clause and its terminating token lie wholly inside the window.
func (s *Source) headerPackage(ctx context.Context, f File) (string, bool, error) {
	if f.Lang != "java" && f.Lang != "kotlin" {
		return "", false, nil
	}
	if err := s.valid(ctx); err != nil {
		return "", false, err
	}
	hv, ok := s.view.(HeaderView)
	if !ok {
		return "", false, nil
	}
	a, done, err := s.cache.reserveProjection(ctx, s.id.RootID, MaxHeaderBytes, s.transient)
	if err != nil {
		if errors.Is(err, ErrLimit) {
			return "", false, nil
		}
		return "", false, err
	}
	defer done()
	data, err := hv.Header(ctx, f)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRevoked) {
			return "", false, err
		}
		return "", false, nil
	}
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
	pkg, known := parseHeaderPackage(f.Lang, data, syn)
	return pkg, known, nil
}

func parseHeaderPackage(lang string, data []byte, syn Syntax) (string, bool) {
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
	for _, node := range syn.Nodes {
		if node.Kind == "ERROR" && node.Start < termEnd {
			return "", false
		}
	}
	if !cleanHeaderPrefix(data[:n.Start]) {
		return "", false
	}
	raw := string(data[n.Start:n.End])
	pkg, ok := extractCleanPackageName(raw)
	if !ok {
		return "", false
	}
	return pkg, true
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
			closed := false
			for end+1 < len(data) {
				if data[end] == '*' && data[end+1] == '/' {
					pos = end + 2
					closed = true
					break
				}
				end++
			}
			if !closed {
				return len(data)
			}
			continue
		}
		break
	}
	return pos
}

func cleanHeaderPrefix(prefix []byte) bool {
	if !utf8.Valid(prefix) {
		return false
	}
	pos := skipHeaderTrivia(prefix, 0, true)
	return pos == len(prefix)
}

func extractCleanPackageName(raw string) (string, bool) {
	s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), ";"))
	if !strings.HasPrefix(s, "package") {
		return "", false
	}
	rest := s[len("package"):]
	if rest == "" {
		return "", false
	}
	first, _ := utf8.DecodeRuneInString(rest)
	if !unicode.IsSpace(first) && !strings.HasPrefix(rest, "/*") {
		return "", false
	}
	rest = stripInlineComments(rest)
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	var out strings.Builder
	segments := strings.Split(rest, ".")
	for i, seg := range segments {
		seg = strings.TrimSpace(seg)
		if !validPackageIdent(seg) {
			return "", false
		}
		if i > 0 {
			out.WriteByte('.')
		}
		out.WriteString(seg)
	}
	return out.String(), true
}

func stripInlineComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return ""
			}
			b.WriteByte(' ')
			i += 2 + end + 2
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '/' {
			nl := strings.IndexAny(s[i+2:], "\r\n")
			if nl < 0 {
				return ""
			}
			b.WriteByte(' ')
			i += 2 + nl
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func validPackageIdent(seg string) bool {
	if seg == "" {
		return false
	}
	if strings.HasPrefix(seg, "`") && strings.HasSuffix(seg, "`") && len(seg) > 2 {
		inner := seg[1 : len(seg)-1]
		return !strings.ContainsAny(inner, "`\r\n")
	}
	for i, r := range seg {
		if i == 0 {
			if !unicode.IsLetter(r) && r != '_' && r != '$' {
				return false
			}
		} else if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '$' {
			return false
		}
	}
	return true
}
