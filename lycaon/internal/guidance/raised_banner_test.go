package guidance

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A raised banner code renders once unless its copy is already in the output.
// Output text that happens to name the code decides nothing.
func TestRaisedBannerCountFollowsRaisedFacts(t *testing.T) {
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	e := NewToolOutputEnricher(hints, nil, nil)

	raises := map[string]func(code policycode.Code) ToolResultFacts{
		"once": func(code policycode.Code) ToolResultFacts {
			return ToolResultFacts{}.WithFeedback(code, nil, nil)
		},
		"twice": func(code policycode.Code) ToolResultFacts {
			return ToolResultFacts{}.WithFeedback(code, nil, nil).Merge(ToolResultFacts{}.WithFeedback(code, nil, nil))
		},
		"rendered by a sibling": func(code policycode.Code) ToolResultFacts {
			return ToolResultFacts{}.Merge(ToolResultFacts{}.WithFeedback(code, nil, nil).WithRendered(code))
		},
	}
	banners := 0
	for id, entry := range hints.HintCodes {
		if strings.TrimSpace(entry.Emit) != EmitBanner {
			continue
		}
		code, ok := registered.Lookup(id)
		if !ok {
			t.Fatalf("undeclared banner code %q", id)
		}
		banners++
		message := e.bannerMessage(t.Context(), id, nil)
		codeLine := codeLinePrefix + " " + id
		for raise, facts := range raises {
			for _, body := range []string{"ok", "ok\n" + codeLine} {
				in := EnrichInput{
					SessionID: "s1",
					Session:   &api.Session{ID: "s1"},
					Tool:      "read",
					Output:    body,
					Facts:     facts(code),
				}
				got := e.Enrich(t.Context(), in)
				want := 0
				if message != "" && !in.Facts.RenderedCode(code) {
					want = 1
				}
				if added := strings.Count(got.Output, codeLine) - strings.Count(body, codeLine); added != want {
					t.Errorf("%s raised %s, body %q: %d banners, want %d\n%s", code, raise, body, added, want, got.Output)
				}
				if !got.Facts.HasCode(code) {
					t.Errorf("%s raised %s: code dropped from facts", code, raise)
				}
				if want == 1 && !got.Facts.RenderedCode(code) {
					t.Errorf("%s raised %s: rendered banner not recorded", code, raise)
				}
			}
		}
	}
	if banners == 0 {
		t.Fatal("stock hint registry declares no banner codes")
	}
}
