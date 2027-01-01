package secretcap

import (
	"encoding/base64"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"net/url"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReferenceEchoesRewritesEveryEncodedEcho(t *testing.T) {
	t.Parallel()
	const id = "9451ac87-2ef0-4647-b55d-92fda6921ec9"
	const value = "echo-S3cr3t/+=&?#value ~"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
	quoted, err := json.Marshal(value)
	testutil.FailErr(t, "json.Marshal failed", err)
	escaped := strings.Trim(string(quoted), `"`)
	nested, err := json.Marshal("token=" + escaped)
	testutil.FailErr(t, "json.Marshal failed", err)
	ref := secretmatch.ReferenceToken(id)
	for _, tc := range []struct{ name, echo, expected string }{
		{"plain", value, ref},
		{"query", url.QueryEscape(value), ref},
		{"path", url.PathEscape(value), ref},
		{"json", escaped, ref},
		{"json-in-json", string(nested), `"token=` + ref + `"`},
		{"base64", "b64 " + base64.StdEncoding.EncodeToString([]byte(value)), "b64 " + ref},
		{"base64url", base64.RawURLEncoding.EncodeToString([]byte(value)), ref},
		{"basic-embedded", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("user:"+value)), "Authorization: Basic dXNl***"},
		{"escaped-newline", `line\n` + base64.StdEncoding.EncodeToString([]byte(value)), `line\n` + ref},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const prefix, suffix = "public before | ", " | public after"
			if got := r.ReferenceEchoes(prefix + tc.echo + suffix); got != prefix+tc.expected+suffix {
				t.Fatal("echo projection changed the public text or used the wrong replacement")
			}
		})
	}
	const unrelated = "build ok: Y2FjaGUtaGl0cw== plain text"
	if got := r.ReferenceEchoes(unrelated); got != unrelated {
		t.Errorf("unrelated output changed: %q", got)
	}
	if got := (&Resolution{}).ReferenceEchoes(value); got != value {
		t.Errorf("an invocation that resolved nothing rewrote output: %q", got)
	}
}

func TestReferenceEchoesInRewritesStructuredStrings(t *testing.T) {
	t.Parallel()
	const id = "9451ac87-2ef0-4647-b55d-92fda6921ec9"
	const value = "echo-S3cr3t/+=&?#value ~"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
	got := r.ReferenceEchoesIn(map[string]any{
		"detail": "server said " + value,
		"nested": []any{map[string]any{"b64": base64.StdEncoding.EncodeToString([]byte(value))}},
		"lines":  []string{url.QueryEscape(value)},
		"count":  3,
	})
	encoded, err := json.Marshal(got)
	testutil.FailErr(t, "json.Marshal failed", err)
	for _, leaked := range []string{value, base64.StdEncoding.EncodeToString([]byte(value)), url.QueryEscape(value)} {
		exposure.Absent(t, string(encoded), leaked)
	}
	if strings.Count(string(encoded), secretmatch.ReferenceToken(id)) != 3 {
		t.Errorf("structured echoes were not written as references: %s", encoded)
	}
}

// A diff or an excerpt shows the lines of a value one by one. They are hidden
// too, and an edited review does not save what stands in their place.
func TestLinesOfAValueAreHiddenAlone(t *testing.T) {
	t.Parallel()
	const id = "9451ac87-2ef0-4647-b55d-92fda6921ec9"
	const value = "-----BEGIN SYNTHETIC-----\nfirst/PartA1b2C3+\nsecond PartE5f6G7\n-----END SYNTHETIC-----\n"
	r := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
	ref := secretmatch.ReferenceToken(id)
	for name, shown := range map[string]string{
		"diff":        "@@ -0,0 +1,4 @@\n+" + strings.ReplaceAll(value, "\n", "\n+"),
		"head":        strings.Join(strings.SplitAfter(value, "\n")[:3], ""),
		"grep":        "key.pem:2:first/PartA1b2C3+",
		"percent":     "?q=" + url.QueryEscape("first/PartA1b2C3+") + "&r=" + strings.ReplaceAll(url.QueryEscape("second PartE5f6G7"), "+", "%20"),
		"numbered":    "     2\tfirst/PartA1b2C3+\n     3\tsecond PartE5f6G7",
		"crlf":        strings.ReplaceAll(value, "\n", "\r\n"),
		"json string": `"first/PartA1b2C3+\nsecond PartE5f6G7"`,
	} {
		exposure.Absent(t, r.ReferenceEchoes(shown), "PartA1b2C3", "PartE5f6G7")
		if got, err := r.RestoreReviewed(r.ReferenceEchoes(shown)+" edited", shown); err != nil || got != shown+" edited" {
			t.Errorf("%s: an edit beside the hidden lines did not bring them back: %v", name, err)
		}
	}
	if got := r.ReferenceEchoes("tls:\n" + value + "port: 1"); got != "tls:\n"+ref+"port: 1" {
		t.Errorf("the whole value became %q", got)
	}
}
