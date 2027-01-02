package httpaction

import (
	"net/url"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// A reference bound where the schema expects structure is screened as an
// undeclared argument, so wire provenance must accept every path shape and map
// each consumed argument slot to its corresponding wire component.
func TestWireProvenanceAcceptsReferenceInEveryArgumentPosition(t *testing.T) {
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "load native tool manifest", err)
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load bundled schemas", err)
	props := map[string]any{}
	for _, row := range manifest.ToolContractRows() {
		if row.SecretReferenceSurface == nativemanifest.SecretSurfaceHTTPRequest {
			props, _ = schemas.Tools[row.Tool].Schema["properties"].(map[string]any)
		}
	}
	if len(props) == 0 {
		t.Fatal("no HTTP request surface schema")
	}
	const secretValue = "shape opaque/value"
	service, _ := managedRequestService(t)
	secret := hostSecret(t, service, "shape", "Shape", secretValue)
	for name := range props {
		args := map[string]any{name: secret.Reference}
		resolved, err := service.Resolve(t.Context(), args, secretcap.ResolveContext{ProjectID: testdbseed.DefaultProjectID})
		testutil.FailErr(t, "resolve "+name, err)
		protected := wireProvenance(resolved.Arguments, resolved, outboundRequest{})
		if !secretmatch.HTTPArgumentConsumed(resolved.Arguments, "/"+name) && len(protected) > 0 {
			t.Errorf("%s: exempt argument protected wire components %v", name, protected)
		}
		resolved.Finish(t.Context())
	}

	sending := outboundRequest{
		url:        "https://api.example.test/items?token=" + url.QueryEscape(secretValue),
		hostHeader: secretValue,
		headers: []outboundhttp.Header{
			{Name: "X-Custom", Value: secretValue},
			{Name: "Authorization", Value: "Bearer " + secretValue},
		},
		body: []byte(secretValue),
	}
	hostIdx := len(sending.headers) + 1
	bodyIdx := hostIdx + 1

	consumedCases := []struct {
		name      string
		args      map[string]any
		wantIndex int
		wantValue string
	}{
		{
			name:      "url",
			args:      map[string]any{"url": secret.Reference},
			wantIndex: 0,
			wantValue: sending.url,
		},
		{
			name:      "query",
			args:      map[string]any{"query": map[string]any{"token": secret.Reference}},
			wantIndex: 0,
			wantValue: url.QueryEscape(secretValue),
		},
		{
			name:      "headers",
			args:      map[string]any{"headers": []any{map[string]any{"name": "X-Custom", "value": secret.Reference}}},
			wantIndex: 1,
			wantValue: secretValue,
		},
		{
			name:      "auth",
			args:      map[string]any{"auth": map[string]any{"scheme": "bearer", "token": secret.Reference}},
			wantIndex: 2,
			wantValue: "Bearer " + secretValue,
		},
		{
			name:      "host_header",
			args:      map[string]any{"host_header": secret.Reference},
			wantIndex: hostIdx,
			wantValue: secretValue,
		},
		{
			name:      "body_form",
			args:      map[string]any{"body_form": map[string]any{"secret": secret.Reference}},
			wantIndex: bodyIdx,
			wantValue: url.QueryEscape(secretValue),
		},
		{
			name:      "body_json",
			args:      map[string]any{"body_json": map[string]any{"secret": secret.Reference}},
			wantIndex: bodyIdx,
			wantValue: secretValue,
		},
		{
			name:      "body_text",
			args:      map[string]any{"body_text": secret.Reference},
			wantIndex: bodyIdx,
			wantValue: secretValue,
		},
		{
			name:      "form",
			args:      map[string]any{"form": []any{map[string]any{"name": "field", "value": secret.Reference}}},
			wantIndex: bodyIdx,
			wantValue: secretValue,
		},
	}

	for _, tc := range consumedCases {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := service.Resolve(t.Context(), tc.args, secretcap.ResolveContext{ProjectID: testdbseed.DefaultProjectID})
			testutil.FailErr(t, "resolve "+tc.name, err)
			defer resolved.Finish(t.Context())
			protected := wireProvenance(resolved.Arguments, resolved, sending)
			if !slices.Contains(protected[tc.wantIndex], tc.wantValue) {
				t.Fatalf("%s: wireProvenance[%d] = %v, want %q (all=%v)", tc.name, tc.wantIndex, protected[tc.wantIndex], tc.wantValue, protected)
			}
		})
	}
}
