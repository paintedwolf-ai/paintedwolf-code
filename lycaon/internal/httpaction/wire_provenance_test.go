package httpaction

import (
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// A reference bound where the schema expects structure is screened as an
// undeclared argument, so wire provenance must accept every path shape.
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
	service, _ := managedRequestService(t)
	secret := hostSecret(t, service, "shape", "Shape", "shape-opaque-value")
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
}
