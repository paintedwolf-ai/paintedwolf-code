package errortext

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var rustSourceDirs = []string{
	"lycaon/internal/generation/native/src",
	"lycaon/internal/decide/native/src",
	"lycaon/internal/documentcore/native/src",
	"lycaon-den/src-tauri/src",
	"lycaon-den/src-tauri/crates",
}

var (
	rustFnHeader         = regexp.MustCompile(`\bfn\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?:<[^>]*>)?\s*\(`)
	rustLetBinding       = regexp.MustCompile(`\blet\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)(?:\s*:\s*[^=]+)?\s*=\s*([^;]+);`)
	rustErrToStringStart = regexp.MustCompile(`^(?:&?\s*)?(?:err|error|e|io_err|cause|msg_err)\s*\.\s*to_string\s*\(\s*\)`)
	rustErrFormatStart   = regexp.MustCompile(`^format!\s*\(\s*"[^"]*\{(?:err|error|e)(?::[^}]*)?\}[^"]*"`)
	rustErrFormatArgHead = regexp.MustCompile(`^format!\s*\(\s*"[^"]*\{\s*(?::[^}]*)?\s*\}[^"]*"\s*,\s*(?:err|error|e)\b`)
	rustDirectMatcher    = regexp.MustCompile(`(?:\b(?:err|error|e|io_err|cause)\s*\.\s*to_string\s*\(\s*\)|format!\s*\(\s*"[^"]*\{(?:err|error|e)(?::[^}]*)?\}[^"]*"\s*\))(?:\s*\.\s*(?:to_ascii_lowercase|to_lowercase|trim|trim_start_matches|trim_end_matches)\s*\([^)]*\))*\s*(?:\.\s*(?:contains|starts_with|strip_prefix|ends_with|strip_suffix)\s*\(|==|!=)`)
)

// checkRustErrorText scans production Rust files for error text from
// to_string() or format!("{e}") flowing into .contains, .starts_with,
// .strip_prefix, .ends_with, .strip_suffix, ==, !=, or match within the same
// function.
func checkRustErrorText(r *invariants.Run) {
	checked := 0
	for _, dir := range rustSourceDirs {
		for _, f := range r.Tree(dir, ".rs") {
			if isRustTestFile(f.Rel) {
				continue
			}
			checked++
			rel := dir + "/" + f.Rel
			scanRustFile(r, rel, f.Text())
		}
	}
	r.Expect(checked, "production Rust source files")
}

func isRustTestFile(rel string) bool {
	if strings.HasPrefix(rel, "tests/") || strings.Contains(rel, "/tests/") {
		return true
	}
	return strings.HasSuffix(rel, "_tests.rs") || strings.HasSuffix(rel, "_test.rs") || strings.HasSuffix(rel, "/tests.rs") || rel == "tests.rs"
}

func scanRustFile(r *invariants.Run, rel, src string) {
	cleaned := stripRustCommentsAndTestModules(src)
	for _, fn := range extractRustFunctions(cleaned) {
		inspectRustFunction(r, rel, fn.name, fn.body)
	}
}

type rustFunc struct {
	name string
	body string
}

func extractRustFunctions(src string) []rustFunc {
	var out []rustFunc
	matches := rustFnHeader.FindAllStringSubmatchIndex(src, -1)
	for _, m := range matches {
		name := src[m[2]:m[3]]
		openBrace := findRustBodyStart(src, m[1])
		if openBrace < 0 {
			continue
		}
		closeBrace := findMatchingBrace(src, openBrace)
		if closeBrace < 0 {
			continue
		}
		out = append(out, rustFunc{
			name: name,
			body: src[openBrace+1 : closeBrace],
		})
	}
	return out
}

func inspectRustFunction(r *invariants.Run, rel, fnName, body string) {
	key := rel + ":" + fnName
	if rustDirectMatcher.MatchString(body) {
		if !r.Exempt(key) {
			r.Report("%s branches directly on error text", key)
		}
		return
	}
	tainted := map[string]bool{}
	for _, m := range rustLetBinding.FindAllStringSubmatch(body, -1) {
		varName := m[1]
		rhs := strings.TrimSpace(m[2])
		if rustErrToStringStart.MatchString(rhs) || rustErrFormatStart.MatchString(rhs) || rustErrFormatArgHead.MatchString(rhs) {
			tainted[varName] = true
			continue
		}
		for v := range tainted {
			if regexp.MustCompile(`^(?:&?\s*)?` + regexp.QuoteMeta(v) + `\b`).MatchString(rhs) {
				tainted[varName] = true
				break
			}
		}
	}
	for v := range tainted {
		qv := regexp.QuoteMeta(v)
		matcher := regexp.MustCompile(
			`\b` + qv + `(?:\s*\.\s*(?:to_ascii_lowercase|to_lowercase|trim|trim_start_matches|trim_end_matches)\s*\([^)]*\))*\s*(?:\.\s*(?:contains|starts_with|strip_prefix|ends_with|strip_suffix)\s*\(|==|!=)` +
				`|(?:==|!=)\s*` + qv + `\b` +
				`|\bmatch\s+(?:&?\s*)?` + qv + `(?:\s*\.\s*as_str\s*\(\s*\))?\s*\{`,
		)
		if matcher.MatchString(body) {
			if !r.Exempt(key) {
				r.Report("%s branches on error text variable %s", key, v)
			}
			return
		}
	}
}

func stripRustCommentsAndTestModules(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	i := 0
	for i < len(src) {
		if src[i] == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if src[i] == '/' && i+1 < len(src) && src[i+1] == '*' {
			depth := 1
			i += 2
			for i < len(src) && depth > 0 {
				if src[i] == '/' && i+1 < len(src) && src[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			continue
		}
		if strings.HasPrefix(src[i:], "#[cfg(test)]") {
			open := strings.IndexByte(src[i:], '{')
			if open >= 0 {
				closeIdx := findMatchingBrace(src, i+open)
				if closeIdx >= 0 {
					i = closeIdx + 1
					continue
				}
			}
		}
		b.WriteByte(src[i])
		i++
	}
	return b.String()
}

func findRustBodyStart(src string, start int) int {
	depth := 1
	i := start
	for i < len(src) && depth > 0 {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
		case '"':
			i = skipRustString(src, i)
			continue
		case '\'':
			if next, ok := skipRustCharLit(src, i); ok {
				i = next
				continue
			}
		}
		i++
	}
	for i < len(src) {
		switch src[i] {
		case '{':
			return i
		case ';':
			return -1
		case '"':
			i = skipRustString(src, i)
			continue
		case '\'':
			if next, ok := skipRustCharLit(src, i); ok {
				i = next
				continue
			}
		}
		i++
	}
	return -1
}

func findMatchingBrace(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '"':
			i = skipRustString(src, i) - 1
		case '\'':
			if next, ok := skipRustCharLit(src, i); ok {
				i = next - 1
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func skipRustString(src string, start int) int {
	i := start + 1
	for i < len(src) {
		if src[i] == '\\' {
			i += 2
			continue
		}
		if src[i] == '"' {
			return i + 1
		}
		i++
	}
	return len(src)
}

// skipRustCharLit skips a Rust character literal like '"' or '\n' while leaving
// lifetime tokens like 'a alone.
func skipRustCharLit(src string, start int) (int, bool) {
	if start+2 < len(src) && src[start+1] != '\\' && src[start+1] != '\'' && src[start+2] == '\'' {
		return start + 3, true
	}
	if start+3 < len(src) && src[start+1] == '\\' {
		for j := start + 2; j < len(src) && j <= start+8; j++ {
			if src[j] == '\'' {
				return j + 1, true
			}
		}
	}
	return start, false
}
