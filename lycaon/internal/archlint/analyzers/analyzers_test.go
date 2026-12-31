package analyzers_test

import (
	"encoding/json"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/lycaon/lycaon/internal/archlint/analyzers"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReexport(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), analyzers.Reexport, "forward")
}

func TestSelfEmbed(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), analyzers.SelfEmbed, "split")
}

func TestMarshalEmbed(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), analyzers.MarshalEmbed, "marshalembed")
}

type testMarshalWire struct {
	Items []string `json:"items"`
}

func (w testMarshalWire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Items) }

type testMarshalOtherWire struct {
	Values []string `json:"values"`
}

func (w testMarshalOtherWire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Values) }

type testMarshalSkipped struct {
	testMarshalWire `json:"-"`
	Extra           bool `json:"extra"`
}

type testMarshalDecided struct {
	testMarshalWire
	Extra bool `json:"extra"`
}

func (d testMarshalDecided) MarshalJSON() ([]byte, error) { return json.Marshal(d.Extra) }

type testMarshalCanceled struct {
	testMarshalWire
	testMarshalOtherWire
	Extra bool `json:"extra"`
}

func TestMarshalEmbedRealJSONBehavior(t *testing.T) {
	skippedJSON, err := json.Marshal(testMarshalSkipped{Extra: true})
	testutil.FailErr(t, "marshal skipped", err)
	if string(skippedJSON) != "null" {
		t.Fatalf("skipped JSON = %s, want null (promoted MarshalJSON hides Extra despite json:\"-\")", skippedJSON)
	}

	decidedJSON, err := json.Marshal(testMarshalDecided{Extra: true})
	testutil.FailErr(t, "marshal decided", err)
	if string(decidedJSON) != "true" {
		t.Fatalf("decided JSON = %s, want true (own MarshalJSON decides encoding)", decidedJSON)
	}

	canceledJSON, err := json.Marshal(testMarshalCanceled{Extra: true})
	testutil.FailErr(t, "marshal canceled", err)
	var decoded map[string]any
	testutil.FailErr(t, "decode canceled", json.Unmarshal(canceledJSON, &decoded))
	if extra, ok := decoded["extra"].(bool); !ok || !extra {
		t.Fatalf("canceled JSON = %s, want extra:true preserved when two MarshalJSON methods cancel out", canceledJSON)
	}
}

func TestCopyDrop(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), analyzers.CopyDrop, "copies")
}

func TestIdentLit(t *testing.T) {
	for flag, value := range map[string]string{"identity-fields": "ident/owner.Ref.ID", "identity-owner": "ident/owner"} {
		if err := analyzers.IdentLit.Flags.Set(flag, value); err != nil {
			testutil.FailErr(t, "analyzers.IdentLit.Flags.Set failed", err)
		}
	}
	analysistest.Run(t, analysistest.TestData(), analyzers.IdentLit, "ident/use")
}

func TestIdentLitRefusesMalformedFields(t *testing.T) {
	for _, bad := range []string{"ID", "Ref.ID"} {
		if err := analyzers.IdentLit.Flags.Set("identity-fields", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTestImport(t *testing.T) {
	if err := analyzers.TestImport.Flags.Set("test-support", `test$`); err != nil {
		testutil.FailErr(t, "analyzers.TestImport.Flags.Set failed", err)
	}
	analysistest.Run(t, analysistest.TestData(), analyzers.TestImport, "prod", "prod/fixturetest")
}
