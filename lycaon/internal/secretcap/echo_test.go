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
		{"basic-embedded", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("user:"+value)), "Authorization: Basic ***"},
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
