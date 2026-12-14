package curl

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCurlProtectedLocationFacts(t *testing.T) {
	const value = "fixture-value-only"
	for _, tc := range []struct {
		name, location, path string
		crossOrigin          bool
	}{
		{"same-query", "/example?fixture=" + value, "/example", false},
		{"headers-only", "/example?fixture=" + value, "/example", false},
		{"verbose-only", "/example?fixture=" + value, "/example", false},
		{"other-query", "/example?fixture=" + value, "/example", true},
		{"encoded", "/example?fixture=%66" + value[1:], "/example", true},
		{"path", "/example/" + value, "/example/REF", true},
		{"invalid-after", "/example?q=%66" + value[1:] + "&bad=%zz", "/example", true},
		{"invalid-before", "/example?bad=%zz&q=%66" + value[1:], "/example", true},
		{"invalid-path", "/%zz/example?q=%66" + value[1:], "/%25zz/example", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := testsecret.New(t, h.tc.Identity.ProjectID, h.tc.Identity.SessionID, h.tc.Identity.SessionID)
			matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
			testutil.FailErr(t, "build matcher", err)
			matcher.SetFingerprinter(f.Fingerprinter)
			h.owners.HTTP.SecretMatcher = matcher
			h.owners.HTTP.SecretAsk = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
				return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
			}
			ref := f.Put(t, "fixture", value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
			var initial, followed atomic.Int32
			location := tc.location
			origin := ""
			if tc.crossOrigin {
				b := pyhttpfixture.CountConnections(&followed)
				defer b.Close()
				origin = b.URL
				location = origin + location
			}
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/start" {
					followed.Add(1)
					return
				}
				initial.Add(1)
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			}))
			defer a.Close()
			if origin == "" {
				origin = a.URL
			}
			flags := []string{"-L"}
			if tc.name != "verbose-only" {
				flags = append(flags, "-i")
			}
			if tc.name != "headers-only" {
				flags = append(flags, "-v")
			}
			prepared, _, err := h.prepare(append(flags, "-H", "X-Fixture: "+ref, a.URL+"/start")...)
			testutil.FailErr(t, "prepare curl", err)
			ctx := h.tc
			ctx.Effects.CanonicalArgs = prepared.Review.Arguments()
			ctx.Effects.Secrets = f.Resolve(t, ctx.Effects.CanonicalArgs)
			var output, diagnostic bytes.Buffer
			result, err := prepared.InvokeOwner(t.Context(), ctx, commandprogram.Streams{Output: &output, Error: &diagnostic})
			if output.Len() != 0 || diagnostic.String() != "curl: "+a.URL+"/start [HTTP_REQUEST_FAILED]\n" {
				t.Fatal("refused redirect must emit only the original target and stop code on stderr")
			}
			reject := toolrejection.AsToolReject(err)
			if initial.Load() != 1 || followed.Load() != 0 || result.StopCode != policycode.HttpRequestFailed || reject == nil {
				t.Fatal("curl did not refuse the protected redirect after exactly one request")
			}
			refs, _ := reject.Data["redirect_secret_references"].([]string)
			hops, _ := reject.Data["redirects"].([]any)
			if !slices.Equal(refs, []string{ref}) || len(hops) != 1 {
				t.Fatal("missing matched references or hop")
			}
			hop, ok := hops[0].(map[string]any)
			if !ok || hop["url"] != a.URL+"/start" || hop["location"] != origin+strings.ReplaceAll(tc.path, "REF", ref) {
				t.Fatal("unexpected redirect facts")
			}
			ctx.Effects.Secrets.Finish(t.Context())
			uses, err := f.Service.Uses(t.Context(), h.tc.Identity.ProjectID, ref, 0)
			testutil.FailErr(t, "read first-hop use", err)
			if len(uses.Items) != 1 || uses.Items[0].Delivery != secretcap.DeliveryHandedOff {
				t.Fatal("first-hop delivery was not retained")
			}
		})
	}
}
