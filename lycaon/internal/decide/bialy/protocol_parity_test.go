package bialy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSharedProtocolParityTableMatchesGoWireAndExitCodes(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "protocol-parity.json"))
	testutil.FailErr(t, "read shared protocol-parity.json", err)

	var fixture struct {
		ExitCodes struct {
			NoCapableDevice int `json:"no_capable_device"`
			NoGPU           int `json:"no_gpu"`
		} `json:"exit_codes"`
		Exchanges []struct {
			Name     string `json:"name"`
			Request  string `json:"request"`
			Response string `json:"response"`
		} `json:"exchanges"`
	}
	testutil.FailErr(t, "decode shared protocol-parity.json", json.Unmarshal(raw, &fixture))

	if fixture.ExitCodes.NoCapableDevice != exitNoCapableDevice {
		t.Fatalf("exitNoCapableDevice = %d, fixture = %d", exitNoCapableDevice, fixture.ExitCodes.NoCapableDevice)
	}
	if fixture.ExitCodes.NoGPU != exitNoGPU {
		t.Fatalf("exitNoGPU = %d, fixture = %d", exitNoGPU, fixture.ExitCodes.NoGPU)
	}
	builtRequests := map[string]request{
		"hello": {
			ID:     1,
			Method: methodHello,
		},
		"decide_noul": {
			ID:     2,
			Method: methodDecide,
			Head:   decide.Head("turn-load"),
			State:  map[string]any{"a": "x", "b": 1},
			Questions: map[string]decide.Question{
				"q": {
					Kind:         decide.KindNoul,
					Instructions: "hello",
				},
			},
		},
		"rank": {
			ID:         3,
			Method:     methodRank,
			Head:       decide.Head("code-rank"),
			Task:       "hello",
			Candidates: []string{"world", "hello world"},
		},
		"unknown_method_error": {
			ID:     4,
			Method: "bogus",
		},
	}

	seen := map[string]bool{}
	for _, ex := range fixture.Exchanges {
		if seen[ex.Name] {
			t.Fatalf("exchange %q appears twice in protocol-parity.json", ex.Name)
		}
		seen[ex.Name] = true
		built, ok := builtRequests[ex.Name]
		if !ok {
			t.Fatalf("unhandled exchange %q in protocol-parity.json", ex.Name)
		}
		gotReqBytes, err := json.Marshal(built)
		if err != nil {
			t.Fatalf("%s: marshal built request: %v", ex.Name, err)
		}
		var gotReqJSON, wantReqJSON any
		if err := json.Unmarshal(gotReqBytes, &gotReqJSON); err != nil {
			t.Fatalf("%s: unmarshal built request json: %v", ex.Name, err)
		}
		if err := json.Unmarshal([]byte(ex.Request), &wantReqJSON); err != nil {
			t.Fatalf("%s: unmarshal recorded request json: %v", ex.Name, err)
		}
		if !reflect.DeepEqual(gotReqJSON, wantReqJSON) {
			t.Fatalf("%s: Go built request mismatch:\n got: %s\nwant: %s", ex.Name, gotReqBytes, ex.Request)
		}

		var resp response
		if err := json.Unmarshal([]byte(ex.Response), &resp); err != nil {
			t.Fatalf("%s: unmarshal response: %v", ex.Name, err)
		}
		if resp.ID != built.ID {
			t.Fatalf("%s: response id = %d, want %d", ex.Name, resp.ID, built.ID)
		}
		switch ex.Name {
		case "hello":
			if resp.Engine == nil || resp.Engine.Name != "Bialy" || resp.Engine.Model != "tiny/model" || resp.Engine.Device != "cpu" {
				t.Fatalf("%s: decoded hello engine = %+v", ex.Name, resp.Engine)
			}
			if resp.PhysicalDevice.Kind != "cpu" {
				t.Fatalf("%s: decoded physical_device = %+v, want cpu", ex.Name, resp.PhysicalDevice)
			}
		case "decide_noul":
			ans, ok := resp.Answers["q"]
			if !ok {
				t.Fatalf("%s: decoded decide missing answer q: %+v", ex.Name, resp.Answers)
			}
			if ans.Kind != decide.KindNoul || ans.Noul != 0.75 || ans.Confidence != 0.75 {
				t.Fatalf("%s: decoded answer q = %+v, want kind=noul noul=0.75 confidence=0.75", ex.Name, ans)
			}
		case "rank":
			wantScores := scoreList{0.25, 0.875}
			if !reflect.DeepEqual(resp.Scores, wantScores) {
				t.Fatalf("%s: decoded rank scores = %v, want %v", ex.Name, resp.Scores, wantScores)
			}
		case "unknown_method_error":
			const wantErr = `protocol: unknown method "bogus"`
			if resp.Error != wantErr {
				t.Fatalf("%s: decoded error = %q, want %q", ex.Name, resp.Error, wantErr)
			}
		}
	}
	for name := range builtRequests {
		if !seen[name] {
			t.Errorf("exchange %q is missing from protocol-parity.json", name)
		}
	}
}
