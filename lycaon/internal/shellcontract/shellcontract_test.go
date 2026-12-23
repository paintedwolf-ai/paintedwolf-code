package shellcontract_test

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/clientnotice"
	"github.com/lycaon/lycaon/internal/shellcontract"
)

func TestStartupFailureCodesMatchContractAndClientNoticeCatalog(t *testing.T) {
	rawBytes, err := os.ReadFile("contract.json")
	if err != nil {
		t.Fatalf("read contract.json: %v", err)
	}
	var rawDoc struct {
		StartupFailureCodes map[string]string `json:"startup_failure_codes"`
	}
	if err := json.Unmarshal(rawBytes, &rawDoc); err != nil {
		t.Fatalf("decode contract.json: %v", err)
	}
	if len(rawDoc.StartupFailureCodes) == 0 {
		t.Fatal("contract.json declares no startup_failure_codes")
	}

	codes := shellcontract.Values.StartupFailureCodes
	v := reflect.ValueOf(codes)
	typ := v.Type()
	structByTag := make(map[string]string, typ.NumField())
	structValues := make([]string, 0, typ.NumField())
	for i := range typ.NumField() {
		field := typ.Field(i)
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			t.Fatalf("StartupFailureCodes.%s missing json tag", field.Name)
		}
		val := v.Field(i).String()
		structByTag[tag] = val
		structValues = append(structValues, val)
	}

	if len(structByTag) != len(rawDoc.StartupFailureCodes) {
		t.Fatalf("StartupFailureCodes struct has %d fields, contract.json has %d keys",
			len(structByTag), len(rawDoc.StartupFailureCodes))
	}
	for k, want := range rawDoc.StartupFailureCodes {
		got, ok := structByTag[k]
		if !ok {
			t.Errorf("contract.json key %q missing from StartupFailureCodes struct", k)
		} else if got != want {
			t.Errorf("StartupFailureCodes[%q] = %q, want %q", k, got, want)
		}
	}

	all := codes.All()
	sortedAll := slices.Clone(all)
	slices.Sort(sortedAll)
	sortedStruct := slices.Clone(structValues)
	slices.Sort(sortedStruct)
	if !slices.Equal(sortedAll, sortedStruct) {
		t.Fatalf("All() = %v, struct fields = %v", sortedAll, sortedStruct)
	}

	cat, err := clientnotice.Load()
	if err != nil {
		t.Fatalf("load client notices: %v", err)
	}
	startFailures := make(map[string]bool)
	for _, notice := range cat.Notices {
		if notice.StartFailure != nil {
			startFailures[notice.Kind] = true
		}
	}

	seen := make(map[string]bool, len(all))
	for _, code := range all {
		if code == "" || strings.TrimSpace(code) != code {
			t.Fatalf("invalid startup failure code %q in shellcontract", code)
		}
		if seen[code] {
			t.Fatalf("duplicate startup failure code %q in shellcontract", code)
		}
		seen[code] = true
		if code == codes.BuildFailed {
			continue
		}
		if !startFailures[code] {
			t.Errorf("engine startup failure code %q is missing start_failure notice in client-notices catalog", code)
		}
	}
}
