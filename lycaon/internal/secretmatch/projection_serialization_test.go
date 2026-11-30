package secretmatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPublicNeighborsSurviveManagedSerialization(t *testing.T) {
	const value = "fixture/value+with&quoted\"text"
	const ref = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}"
	matcher := matcherWithHarvest(t, managedEvidence(value, ref))
	jsonBody := func(s string) string {
		t.Helper()
		b, err := json.Marshal(s)
		testutil.FailErr(t, "json.Marshal failed", err)
		return string(b[1 : len(b)-1])
	}
	for _, c := range []struct{ name, body string }{
		{"raw", value},
		{"url-escaped", url.QueryEscape(value)},
		{"json-escaped", jsonBody(value)},
		{"nested-json", jsonBody(jsonBody(value))},
		{"base64", base64.StdEncoding.EncodeToString([]byte(value))},
	} {
		t.Run(c.name, func(t *testing.T) {
			const prefix, suffix = "first public marker | ", " | last public marker"
			got, changes := matcher.ProjectLabeledWhere(context.Background(), "", prefix+c.body+suffix, nil)
			if got != prefix+ref+suffix || len(changes) != 1 || changes[0].Reference != ref {
				t.Fatal("projection must replace exactly the managed field and retain both public markers")
			}
		})
	}
}
