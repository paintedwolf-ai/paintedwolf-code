package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type documentedKey struct {
	section, subsection, variable string
	// anyVariable marks a documented section.* or section.<name>.* family.
	anyVariable bool
}

// documentedGitConfigKeys reads the bundled Git's own list of config keys, with a sample name in
// place of each documented placeholder.
func documentedGitConfigKeys(t *testing.T) []documentedKey {
	t.Helper()
	var keys []documentedKey
	for _, line := range strings.Split(gittest.Run(t, t.TempDir(), "help", "--config"), "\n") {
		line = strings.TrimSpace(line)
		first, last := strings.Index(line, "."), strings.LastIndex(line, ".")
		if line == "" || first <= 0 || strings.ContainsAny(line, " \t") {
			continue
		}
		key := documentedKey{section: line[:first], variable: line[last+1:]}
		if first < last {
			key.subsection = line[first+1 : last]
		}
		if strings.HasPrefix(key.variable, "<") || key.variable == "*" {
			key.anyVariable = key.variable == "*"
			key.variable = "sampleVariable"
		}
		if strings.HasPrefix(key.subsection, "<") || key.subsection == "*" {
			key.subsection = "Sample.Name"
		}
		// A few documented names (gitweb's) are read by other programs and cannot be written as Git config.
		if !isConfigName(strings.ToLower(key.section), false) || !isConfigName(strings.ToLower(key.variable), true) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) < 100 {
		t.Fatalf("git help --config listed %d keys", len(keys))
	}
	return keys
}

type listedEntry struct{ key, value string }

// gitListConfig is the bundled Git's reading of a config file it accepts.
func gitListConfig(t *testing.T, text string) []listedEntry {
	t.Helper()
	entries, ok := gitReadConfig(t, text)
	if !ok {
		t.Fatalf("git refuses config %q", text)
	}
	return entries
}

// gitReadConfig is the bundled Git's reading of a config file, and whether Git accepts it.
func gitReadConfig(t *testing.T, text string) ([]listedEntry, bool) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	testutil.FailErr(t, "write config", os.WriteFile(path, []byte(text), 0o600))
	raw, code, err := gitexec.Run(t.Context(), dir, []string{"config", "--file", path, "--list", "--null"}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
	testutil.FailErr(t, "run git config", err)
	if code != 0 {
		return nil, false
	}
	out := string(raw)
	var entries []listedEntry
	for _, record := range strings.Split(out, "\x00") {
		if record == "" {
			continue
		}
		key, value, hasValue := strings.Cut(record, "\n")
		if !hasValue {
			value = "<no value>"
		}
		entries = append(entries, listedEntry{key, value})
	}
	return entries, true
}

// admitsListed decides a Git-listed key against the allowlist the way SanitizeGitConfig decides it.
func admitsListed(t *testing.T, allowed configAllowlist, key string) bool {
	t.Helper()
	first, last := strings.Index(key, "."), strings.LastIndex(key, ".")
	if first < 0 {
		// A variable outside any section.
		return allowed.admits(configEntry{variable: key})
	}
	e := configEntry{section: key[:first], variable: key[last+1:], hasSubsection: first < last}
	if first < last {
		e.subsection = key[first+1 : last]
	}
	return allowed.admits(e)
}

func quotedTestValue(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

// Every key the bundled Git documents, in every way config text spells it, survives sanitizing
// exactly when the allowlist names it, with the value Git read from the source.
func TestSanitizeGitConfigKeepsOnlyAllowlistedKeys(t *testing.T) {
	t.Parallel()
	allowed, err := privateGitConfigAllowlist()
	testutil.FailErr(t, "load allowlist", err)
	keys := documentedGitConfigKeys(t)

	forms := map[string]func(k documentedKey, value string) string{
		"quoted subsection": func(k documentedKey, value string) string {
			return headerFor(k, false) + "\n\t" + k.variable + " = " + quotedTestValue(value) + "\n"
		},
		"legacy dotted subsection": func(k documentedKey, value string) string {
			return headerFor(k, true) + "\n" + k.variable + "=" + quotedTestValue(value) + "\n"
		},
		"same line with comments": func(k documentedKey, value string) string {
			upper := k
			upper.section = strings.ToUpper(k.section)
			return headerFor(upper, false) + " ; c\n " + strings.ToUpper(k.variable) + "\t=  " + quotedTestValue(value) + " # c\n"
		},
		"header then key on one line": func(k documentedKey, value string) string {
			return headerFor(k, false) + " " + k.variable + " = " + quotedTestValue(value) + "\r\n"
		},
		"no value": func(k documentedKey, _ string) string {
			return headerFor(k, false) + " # c\n\t" + k.variable + "\n"
		},
		"empty quoted subsection": func(k documentedKey, value string) string {
			return "[" + k.section + " \"\"]\n\t" + k.variable + " = " + quotedTestValue(value) + "\n"
		},
		"empty dotted subsection": func(k documentedKey, value string) string {
			return "[" + k.section + ".]\n\t" + k.variable + " = " + quotedTestValue(value) + "\n"
		},
	}
	base := gitListConfig(t, privateGitBaseConfig)
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var source strings.Builder
			source.WriteString("\uFEFF# source config\n")
			for i, k := range keys {
				source.WriteString(form(k, fmt.Sprintf("value %d \"quoted\" \\ # ; tab\there", i)))
			}
			read := gitListConfig(t, source.String())
			if len(read) != len(keys) {
				t.Fatalf("git read %d keys from the source, want %d", len(read), len(keys))
			}
			var want []listedEntry
			for _, e := range read {
				if admitsListed(t, allowed, e.key) {
					want = append(want, e)
				}
			}
			if len(want) == 0 && !strings.HasPrefix(name, "empty") {
				t.Fatal("no documented key is allowlisted")
			}
			want = append(want, base...)
			sanitized, err := SanitizeGitConfig([]byte(source.String()), CopiedWorktree)
			testutil.FailErr(t, "sanitize", err)
			if got := gitListConfig(t, string(sanitized)); !slices.Equal(got, want) {
				t.Fatalf("sanitized config reads as\n%v\nwant\n%v", got, want)
			}
		})
	}
}

func headerFor(k documentedKey, legacy bool) string {
	switch {
	case k.subsection == "":
		return "[" + k.section + "]"
	case legacy:
		return "[" + k.section + "." + strings.ToLower(k.subsection) + "]"
	default:
		return "[" + k.section + " \"" + k.subsection + "\"]"
	}
}

// Every allowlisted key is one the bundled Git documents.
func TestPrivateGitConfigAllowlistNamesDocumentedKeys(t *testing.T) {
	t.Parallel()
	allowed, err := privateGitConfigAllowlist()
	testutil.FailErr(t, "load allowlist", err)
	documented := map[string]bool{}
	for _, k := range documentedGitConfigKeys(t) {
		variable := k.variable
		if k.anyVariable {
			variable = "*"
		}
		flat := strings.ToLower(k.section + "." + variable)
		if k.subsection != "" {
			flat = "sub:" + flat
		}
		documented[flat] = true
	}
	isDocumented := func(prefix, key string) bool {
		section, _, _ := strings.Cut(key, ".")
		return documented[prefix+key] || documented[prefix+section+".*"]
	}
	for key := range allowed.plain {
		if !isDocumented("", key) {
			t.Errorf("allowlisted key %s is not documented by the bundled Git", key)
		}
	}
	for key := range allowed.subsections {
		if !isDocumented("sub:", key) {
			t.Errorf("allowlisted key %s with a subsection is not documented by the bundled Git", key)
		}
	}
}

// Text Git refuses is refused whole, never partly kept.
func TestSanitizeGitConfigRefusesWhatGitRefuses(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"[core\n\trepositoryformatversion = 0\n",
		"[core \"x]\n",
		"[core] x = \"open\n",
		"[core] x = bad\\q\n",
		"[core] 9x = 1\n",
		"[core] x # c\n",
		"[core] x = \"a\nb\"\n",
	} {
		if _, ok := gitReadConfig(t, text); ok {
			t.Fatalf("git accepts %q", text)
		}
		if _, err := SanitizeGitConfig([]byte(text), CopiedWorktree); err == nil {
			t.Fatalf("sanitizer accepted %q, which git refuses", text)
		}
	}
}

// Every byte, at every place in a line where Git's grammar treats bytes differently, is read as Git
// reads it: the sanitizer refuses what Git refuses and otherwise keeps what Git read.
func TestSanitizeGitConfigReadsEveryByteAsGitDoes(t *testing.T) {
	t.Parallel()
	allowed, err := privateGitConfigAllowlist()
	testutil.FailErr(t, "load allowlist", err)
	places := map[string]func(b string) string{
		"before the header":           func(b string) string { return b + "[remote \"o\"]\n\turl = x\n" },
		"inside the header":           func(b string) string { return "[remote" + b + "\"o\"]\n\turl = x\n" },
		"in the subsection":           func(b string) string { return "[remote \"o" + b + "\"]\n\turl = x\n" },
		"after the header":            func(b string) string { return "[remote \"o\"]" + b + "url = x\n" },
		"before the variable":         func(b string) string { return "[remote \"o\"]\n" + b + "url = x\n" },
		"before the equals sign":      func(b string) string { return "[remote \"o\"]\n\turl" + b + "= x\n" },
		"after the equals sign":       func(b string) string { return "[remote \"o\"]\n\turl =" + b + "x\n" },
		"at the end of the value":     func(b string) string { return "[remote \"o\"]\n\turl = x" + b + "\n" },
		"in a quoted value":           func(b string) string { return "[remote \"o\"]\n\turl = \"x" + b + "y\"\n" },
		"in a plain section's header": func(b string) string { return "[core" + b + "]\n\tfilemode = x\n" },
	}
	base := gitListConfig(t, privateGitBaseConfig)
	for place, text := range places {
		t.Run(place, func(t *testing.T) {
			t.Parallel()
			for b := 1; b < 256; b++ {
				source := text(string([]byte{byte(b)}))
				read, gitAccepts := gitReadConfig(t, source)
				sanitized, err := SanitizeGitConfig([]byte(source), CopiedWorktree)
				if !gitAccepts {
					if err == nil {
						t.Fatalf("byte %#x: sanitizer accepted %q, which git refuses", b, source)
					}
					continue
				}
				testutil.FailErr(t, fmt.Sprintf("sanitize byte %#x", b), err)
				var want []listedEntry
				for _, e := range read {
					if admitsListed(t, allowed, e.key) {
						want = append(want, e)
					}
				}
				want = append(want, base...)
				if got := gitListConfig(t, string(sanitized)); !slices.Equal(got, want) {
					t.Fatalf("byte %#x in %q: sanitized config reads as\n%v\nwant\n%v", b, source, got, want)
				}
			}
		})
	}
}
