package mutation

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestTouchCoordinatorWriteScopeRefusal(t *testing.T) {
	for _, name := range []string{"no previous effect", "previous operand committed"} {
		t.Run(name, func(t *testing.T) {
			const profile = toolcontract.CoordinatorProfileID
			boundary := nativefixture.Boundary(t)
			boundary.SetPathScopes(sandbox.PathScopeRegistry{
				toolcontract.CoordinatorProductWriteScope: {
					Write: []string{"allowed.txt", "later.txt"},
					Deny:  []string{"denied.txt"},
				},
			})
			h := newHarnessWithBoundary(t, nil, boundary)
			h.tc.Identity.Agent = profile
			h.tc.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
			words := []string{"touch"}
			certainty := toolcontract.EffectNone
			hadEffect := name == "previous operand committed"
			if hadEffect {
				words = append(words, "./allowed.txt")
				certainty = toolcontract.EffectCompleted
			}
			got := h.run("", append(words, "./denied.txt", "./later.txt")...)
			reject := toolrejection.AsToolReject(got.err)
			if reject == nil || reject.Code != policycode.WriteScopeDenied ||
				reject.Data["path"] != "denied.txt" || reject.Data["profile"] != profile ||
				reject.Data["patterns_list"] != "- `allowed.txt`\n- `later.txt`" {
				t.Fatalf("denial = %+v, error = %v", reject, got.err)
			}
			if got.result.Status != 2 || got.result.Terminal != toolcontract.ProducerRefused ||
				got.result.StopCode.String() != reject.Code.String() || got.result.EffectCertainty != certainty ||
				got.result.Complete || got.result.PublicationEligible {
				t.Fatalf("producer = %+v, want typed refusal with effect certainty %s", got.result, certainty)
			}
			if h.absent("allowed.txt") == hadEffect || !h.absent("denied.txt") || !h.absent("later.txt") {
				t.Fatal("write refusal lost a prior effect or allowed a denied or later operand")
			}
		})
	}
}

func TestRecursiveCopyScopePreflightsDescendants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		allowed  bool
	}{
		{"unrestricted", nil, true},
		{"unresolved", []string{"{job}/**"}, false},
		{"excluded child", []string{"tree", "tree/**", "copy", "copy/a", "copy/{job}"}, false},
		{"admitted children", []string{"tree", "tree/**", "copy", "copy/**", "{job}/**"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := mutationBoundary(tc.patterns...)
			h := newHarnessWithBoundary(t, map[string]string{"tree/a": "a", "tree/b": "b"}, b)
			r := h.run("", "cp", "-r", "tree", "copy")
			if tc.allowed {
				if r.err != nil || r.result.Status != 0 || h.read("copy/a") != "a" || h.read("copy/b") != "b" {
					t.Fatalf("admitted copy %v %v", r.result, r.err)
				}
			} else if reject := toolrejection.AsToolReject(r.err); reject == nil || reject.Code != policycode.WriteScopeDenied || r.result.EffectCertainty != toolcontract.EffectNone || !h.absent("copy") {
				t.Fatalf("copy escaped scope %v %v", r.result, r.err)
			}
		})
	}
}
