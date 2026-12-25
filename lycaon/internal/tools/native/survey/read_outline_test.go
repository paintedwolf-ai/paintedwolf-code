package survey

import (
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/logoutline"
	"github.com/lycaon/lycaon/pkg/api"
)

// The outline's declared kind alone selects the response form: every kind,
// with each payload set or unset, renders that kind's form or is refused when
// the kind's own payload is missing.
func TestOutlineResponseFollowsDeclaredKind(t *testing.T) {
	digest := &logoutline.Digest{Format: logoutline.FormatLogfmt, RecordCount: 5, ParsedCount: 5}
	symbols := []fileoutline.Symbol{{Kind: "function", Name: "main", Line: 3}}
	kinds := append(api.AllOutlineKindValues(), api.OutlineKind("unknown"))
	for _, kind := range kinds {
		for _, withDigest := range []bool{false, true} {
			for _, withSymbols := range []bool{false, true} {
				outline := fileoutline.Result{Kind: kind, Path: "f", TotalLines: 5, Source: "tree_sitter"}
				if withDigest {
					outline.LogDigest = digest
				}
				if withSymbols {
					outline.Symbols = symbols
				}
				resp, err := OutlineResponse("f", outline)
				switch {
				case kind == api.OutlineKindSymbols:
					if err != nil || resp.OutlineKind != kind || resp.LogDigest != nil || resp.Symbols == nil {
						t.Fatalf("kind %s digest=%v symbols=%v: resp=%+v err=%v", kind, withDigest, withSymbols, resp, err)
					}
				case kind == api.OutlineKindLogDigest && withDigest:
					if err != nil || resp.OutlineKind != kind || resp.LogDigest != digest || resp.Symbols != nil {
						t.Fatalf("kind %s symbols=%v: resp=%+v err=%v", kind, withSymbols, resp, err)
					}
				default:
					if err == nil {
						t.Fatalf("kind %q digest=%v symbols=%v: want refusal", kind, withDigest, withSymbols)
					}
				}
			}
		}
	}
}
