package query

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Each value has parts that no spelling changes, so a part that shows up
// anywhere is a leak.
var heldSecrets = map[string]struct {
	value string
	parts []string
}{
	"several lines":      {"-----BEGIN SYNTHETIC-----\nfirst-PartA1b2C3\nsecond-PartE5f6G7\n-----END SYNTHETIC-----", []string{"PartA1b2C3", "PartE5f6G7"}},
	"control characters": {"head-PartU1v2\x1b\x7f\u0085\u2028\\u2028'\"\ttail-PartW3x4", []string{"PartU1v2", "PartW3x4"}},
}

type heldFile struct {
	text   string
	decode func([]byte, any) error
	// spelled states the control characters as no screen expects them.
	spelled string
}

var heldFiles = map[string]heldFile{
	"yaml": {"db:\n  user: a\n  key: VALUE\n  port: 1\n", yaml.Unmarshal, `"head-PartU1v2\e\x7F\N\L\\u2028'\"\ttail-PartW3x4"`},
	"toml": {"[db]\nuser = \"a\"\nkey = VALUE\nport = 1\n", toml.Unmarshal, `"head-PartU1v2\u001B\u007F\u0085\u2028\\u2028'\"\ttail-PartW3x4"`},
	"json": {"{\n  \"db\": {\"user\": \"a\", \"key\": VALUE, \"port\": 1}\n}\n", json.Unmarshal, `"head-PartU1v2\u001B\u007F\u0085\u2028\u005cu2028\u0027\"\u0009tail-PartW3x4"`},
}

// structuredEdits are the ways to copy or move a value inside a file; each
// leaves the secret under db.moved.
var structuredEdits = map[string]func(file string) []string{
	"yq copy":         func(file string) []string { return []string{"yq", "-i", ".db.moved = .db.key", file} },
	"yq move":         func(file string) []string { return []string{"yq", "-i", ".db.moved = .db.key | del(.db.key)", file} },
	"yq other layout": func(file string) []string { return []string{"yq", "-i", "-P", ".db.moved = .db.key", file} },
	"python yq": func(file string) []string {
		return []string{"yq", "-i", "--arg", "to", "moved", ".db[$to] = .db.key | del(.db.key)", file}
	},
}

// surfaces is everything a person, the record, the log and the agent get. The
// host screens each text before it leaves; so does this.
type surfaces struct {
	native.ContentReview
	matcher                         *secretmatch.Matcher
	card, diff, record, log, result strings.Builder
}

func (s *surfaces) add(to *strings.Builder, text string) {
	to.WriteString(s.matcher.RedactString(context.Background(), text))
}

func (s *surfaces) PrepareReview(context.Context, string, projectpaths.Resolved, tools.ToolContext) (native.ContentReview, error) {
	return s, nil
}

func (s *surfaces) ApproveText(_ context.Context, before *string, after string, _ tools.ToolContext) (string, error) {
	s.add(&s.card, *before)
	s.add(&s.card, after)
	return after, nil
}

func newHeldSecret(t *testing.T, value string, parts []string) (*harness, *surfaces, *tools.ToolInvocationOut) {
	t.Helper()
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build the matcher", err)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name: "held", Container: "managed secret", Secret: value, RuleID: secretmatch.ManagedRuleID,
			Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true,
		}}
	})
	h, seen, out := newHarness(t, nil), &surfaces{matcher: matcher}, &tools.ToolInvocationOut{}
	h.owners.SecretMatcher, h.owners.Write.ContentApply, h.tc.Effects.Out = matcher, seen, out
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			seen.add(&seen.diff, change.Preview.Before)
			seen.add(&seen.diff, change.Preview.After)
		}
		return nil
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		return slog.String(a.Key, matcher.RedactString(context.Background(), a.Value.String()))
	}})))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		seen.log.WriteString(logged.String())
		exposure.Absent(t, seen.log.String(), parts...)
	})
	return h, seen, out
}

func heldKeys(t *testing.T, file heldFile, text string) map[string]any {
	t.Helper()
	var doc struct{ DB map[string]any }
	testutil.FailErr(t, "decode the file", file.decode([]byte(text), &doc))
	return doc.DB
}

// A managed secret that a structured edit copies or moves stays hidden in the
// approval, the diff, the record, the log and the result, and is found in the
// file later. The file still holds the value itself.
func TestACopiedSecretStaysHidden(t *testing.T) {
	for format, file := range heldFiles {
		for name, secret := range heldSecrets {
			for edit, words := range structuredEdits {
				t.Run(format+"/"+name+"/"+edit, func(t *testing.T) {
					h, seen, out := newHeldSecret(t, secret.value, secret.parts)
					quoted, _ := secretmatch.QuotedLine(secret.value)
					path := "config." + format
					h.write(path, strings.Replace(file.text, "VALUE", quoted, 1))

					// A refused review names the file's text in the error.
					review := h.tc.Files.FileChangeReview
					h.tc.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
						return errors.Join(review(ctx, changes), errors.New("near "+changes[0].Preview.After))
					}
					refused := h.exec("", words(path)...)
					if refused.err == nil {
						t.Fatal("a refused review was saved")
					}
					h.tc.Files.FileChangeReview = review
					done := h.exec("", words(path)...)
					testutil.FailErr(t, "run the edit", done.err)
					for _, r := range []run{refused, done} {
						seen.add(&seen.result, r.stdout)
						seen.add(&seen.result, r.stderr)
						if r.err != nil {
							seen.add(&seen.result, r.err.Error())
						}
					}
					for _, change := range out.FileEdits {
						seen.add(&seen.record, *change.Before)
						seen.add(&seen.record, change.After)
					}

					disk := h.disk(path)
					if heldKeys(t, file, disk)["moved"] != secret.value {
						t.Fatal("the file holds another value than the secret")
					}
					for surface, text := range map[string]string{
						"card": seen.card.String(), "diff": seen.diff.String(), "record": seen.record.String(), "result": seen.result.String(),
						"file": seen.matcher.RedactString(t.Context(), disk),
					} {
						if text == "" {
							t.Fatalf("the %s got nothing", surface)
						}
						if found := exposure.NewScanner(secret.parts...).Found(text); len(found) > 0 {
							t.Errorf("the %s exposes %q", surface, found)
						}
					}
				})
			}
		}
	}
}

// A file may state a secret as no screen expects it. A move writes it again
// and does not carry that spelling along.
func TestAMovedSecretLosesAnUnknownSpelling(t *testing.T) {
	secret := heldSecrets["control characters"]
	for format, file := range heldFiles {
		for _, edit := range []string{"yq move", "python yq"} {
			t.Run(format+"/"+edit, func(t *testing.T) {
				h, seen, _ := newHeldSecret(t, secret.value, secret.parts)
				path := "config." + format
				h.write(path, strings.Replace(file.text, "VALUE", file.spelled, 1))
				testutil.FailErr(t, "run the edit", h.exec("", structuredEdits[edit](path)...).err)
				disk := h.disk(path)
				if heldKeys(t, file, disk)["moved"] != secret.value {
					t.Fatal("the file holds another value than the secret")
				}
				exposure.Absent(t, seen.matcher.RedactString(t.Context(), disk), secret.parts...)
			})
		}
	}
}
