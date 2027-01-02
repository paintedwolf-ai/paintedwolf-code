package toolfeedback

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/toolreach"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecoveryCopyUsesFrozenOfferedTools(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tc := range []struct {
		name    string
		offered []string
		listing bool
	}{
		{"native programs offered", []string{"command"}, true},
		{"command missing", []string{"recall"}, false},
		{"no tools offered", []string{}, false},
		{"non-model caller", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.offered != nil {
				ctx = toolreach.WithRequest(ctx, toolreach.Offered(tc.offered).WithPrograms(func(string) bool { return true }))
			}
			// Producer metadata cannot invent an offered recovery tool.
			err := bp.RejectObservation(ctx, "read", "plan_write_only", nil, &toolrejection.ToolReject{
				Code: policycode.ReadIsDirectory, Data: map[string]any{"path": "plans", "can_list_dir": true},
			})
			if err == nil {
				t.Fatal("directory rejection missing")
			}
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Copy == nil {
				t.Fatalf("missing evaluated recovery: %v", err)
			}
			calls, _ := refusal.Facts.FeedbackFor(policycode.ReadIsDirectory).Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
			if got := len(calls) > 0; got != tc.listing {
				t.Fatalf("listing recommendation = %v, want %v: %v", got, tc.listing, calls)
			}
			for _, call := range calls {
				if !slices.Contains(tc.offered, call.Tool) {
					t.Errorf("recovery offers unoffered call %+v", call)
				}
			}
		})
	}
}

func TestRecoveryFactsAreLazyAndKeepTheirRequestSnapshot(t *testing.T) {
	names := []string{"read", "list_dir"}
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names))
	names[1] = "task"
	gc := oar.NewGuardContext()
	tools.RegisterRecoveryFacts(ctx, gc)
	if len(gc.ObservationData) != 0 {
		t.Fatal("recovery facts materialized before a rule referenced them")
	}
	testutil.FailErr(t, "publish selected recovery fact", gc.Ensure("paintedwolf.can_list_dir"))
	act, err := oar.ProjectActivation(gc)
	testutil.FailErr(t, "ProjectActivation can_list_dir", err)
	if act["paintedwolf.can_list_dir"] != true {
		t.Fatal("recovery used a later tool list")
	}
	testutil.FailErr(t, "publish offered inventory", gc.Ensure("paintedwolf.offered_tools"))
	act, err = oar.ProjectActivation(gc)
	testutil.FailErr(t, "ProjectActivation offered_tools", err)
	if got, _ := act["paintedwolf.offered_tools"].([]string); !slices.Equal(got, []string{"read", "list_dir"}) {
		t.Fatalf("offered inventory lost frozen names: %v", got)
	}
	if _, exists := act["paintedwolf.can_read"]; exists {
		t.Fatal("unreferenced recovery fact was materialized")
	}
}

func TestLocalFetchRecoveryOnlyOffersCurrentCaptureTools(t *testing.T) {
	bp := stockBlockPlane(t)
	catalog, err := toolvocab.NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"capture_page": true, "measure_page": true}}}, toolvocab.Provenance{})
	testutil.FailErr(t, "load browser recovery vocabulary", err)
	for _, offered := range [][]string{nil, {"capture_page"}, {"measure_page"}, {"capture_page", "measure_page"}} {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(offered))
		err := bp.RejectObservation(ctx, "fetch_url", "fixture", nil, &toolrejection.ToolReject{Code: policycode.FetchUrlBlocked, Data: map[string]any{"detail": "private address", "can_capture_page": true, "can_measure_page": true}})
		refusal, ok := guidance.RefusalFromError(err)
		if !ok || refusal.Copy == nil {
			t.Fatalf("missing refusal: %v", err)
		}
		calls := toolvocab.NamedTools(catalog, refusal.Copy["fix"])
		for _, call := range calls {
			if !slices.Contains(offered, call) {
				t.Fatalf("recovery invented %s with offered %v", call, offered)
			}
		}
		if len(offered) > 0 && len(calls) == 0 {
			t.Fatalf("offered local recovery omitted for %v", offered)
		}
	}
}

func TestUnmatchedToolDiscoveryUsesCurrentPageFacts(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, state := range []struct {
		name, status string
		more         bool
	}{
		{"legacy", "", false}, {"last page", "no_match", false}, {"more pages", "no_match", true},
	} {
		t.Run(state.name, func(t *testing.T) {
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"request_tools"}))
			err := bp.RejectObservation(ctx, "request_tools", "fixture", nil, &toolrejection.ToolReject{
				Code: policycode.ToolRequestUnmatched, Data: map[string]any{"need": "dispatch a worker", "available": []string{"task"}, "tool_discovery_status": state.status, "tool_discovery_has_more": state.more},
			})
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Code() != policycode.ToolRequestUnmatched || len(refusal.Copy) == 0 {
				t.Fatalf("missing OAR recovery: %v", err)
			}
			fix := refusal.Copy["fix"]
			if strings.Contains(fix, "discovery.entries") != (state.status != "") || strings.Contains(fix, "discovery.next_need") != state.more {
				t.Fatalf("page facts changed remedy: %s", fix)
			}
			if strings.Contains(refusal.Copy["instead"], "next_need") != state.more {
				t.Fatalf("summary invents continuation: %s", refusal.Copy["instead"])
			}
		})
	}
}

// restates reports a flag derived from the one next_action, class,
// refusal_cause, or execution_outcome of a refusal. It never varies apart from
// that value.
func restates(fact string) bool {
	return strings.HasPrefix(fact, "paintedwolf.purpose_") ||
		strings.HasPrefix(fact, "paintedwolf.denied_") ||
		strings.HasPrefix(fact, "paintedwolf.refusal_cause_") ||
		fact == "paintedwolf.prior_statements_completed"
}

// Exercise each intrinsic rejection's declared tool-availability dimensions,
// including the short remedy that accompanies its detailed fix.
func TestRecoveryCatalogueUsesOnlyOfferedRemedies(t *testing.T) {
	bp := stockBlockPlane(t)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load recovery catalogue", err)
	boolFacts := map[string]bool{}
	for _, fact := range recoveryHostFacts(t) {
		boolFacts[fact.Name] = fact.Type == "bool"
	}
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(testutil.CheckoutRoot(t), "lycaon/config/packs/painted-wolf/platform/tools/schemas"))
	testutil.FailErr(t, "load recovery argument schemas", err)
	checked := 0
	for _, code := range slices.Sorted(maps.Keys(cfg.HintCodes)) {
		entry := cfg.HintCodes[code]
		if entry.Anchor != oar.AnchorToolRejected || !slices.Contains(entry.RequiresFacts, "paintedwolf.rejection_code") {
			continue
		}
		var names, states []string
		for _, fact := range entry.RequiresFacts {
			if name, ok := strings.CutPrefix(fact, "paintedwolf.can_"); ok {
				names = append(names, name)
			} else if boolFacts[fact] && !restates(fact) {
				states = append(states, strings.TrimPrefix(fact, "paintedwolf."))
			}
		}
		if len(names) == 0 {
			continue
		}
		dimensions := len(names) + len(states)
		if dimensions > 10 || len(entry.Scenarios) == 0 {
			t.Fatalf("%s needs bounded recovery scenarios: %d dimensions, %d scenarios", code, dimensions, len(entry.Scenarios))
		}
		checked++
		for _, scenario := range entry.Scenarios {
			// Negative masks exercise every state without a model request snapshot.
			for mask := -(1 << len(states)); mask < 1<<dimensions; mask++ {
				t.Run(fmt.Sprintf("%s/%s/%d", code, scenario.ID, mask), func(t *testing.T) {
					vars := guidance.ScenarioVars(entry, scenario)
					stateMask := mask >> len(names)
					if mask < 0 {
						stateMask = -mask - 1
					}
					for bit, state := range states {
						vars[state] = stateMask&(1<<bit) != 0
					}
					tool, _ := vars["tool"].(string)
					if tool == "" && len(entry.Tools) > 0 {
						tool = entry.Tools[0]
					}
					if tool == "" {
						tool = "read"
					}
					var offered []string
					if mask >= 0 {
						offered = []string{tool}
					}
					for bit, name := range names {
						if mask >= 0 && mask&(1<<bit) != 0 && !slices.Contains(offered, name) {
							offered = append(offered, name)
						}
					}
					ctx := t.Context()
					if mask >= 0 {
						ctx = toolreach.WithRequest(ctx, toolreach.Offered(offered))
					}
					var first map[string]string
					for _, spoof := range []bool{false, true} {
						data := maps.Clone(vars)
						for _, name := range names {
							data["can_"+name] = spoof
						}
						err := rejectScenarioObservation(t, bp, ctx, tool, vars, policycodetest.Resolve(t, code), data)
						refusal, ok := guidance.RefusalFromError(err)
						if !ok || refusal.Code().String() != code || len(refusal.Copy) == 0 {
							t.Fatalf("missing evaluated %s recovery: %v", code, err)
						}
						if first != nil && !maps.Equal(first, refusal.Copy) {
							t.Fatal("producer metadata overrode frozen recovery availability")
						}
						first = refusal.Copy
					}
					for _, field := range []string{"fix", "instead"} {
						text := first[field]
						if meta, ok := schemas.ToolMeta(tool); ok {
							for _, arg := range toolschema.ArgFieldPaths(meta.ArgsSchema) {
								text = strings.ReplaceAll(text, "`"+arg+"` argument", "")
							}
						}
						words := strings.FieldsFunc(text, func(r rune) bool {
							return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
						})
						for _, name := range names {
							loadable := slices.Contains(offered, "request_tools") && (vars["tool_loadable"] == true || vars[name+"_loadable"] == true)
							// The refused call is the rule's subject, not a remedy.
							if name != tool && !slices.Contains(offered, name) && !loadable && slices.Contains(words, name) {
								t.Errorf("%s names unavailable %s with offered %v: %s", field, name, offered, first[field])
							}
						}
					}
				})
			}
		}
	}
	if checked == 0 {
		t.Fatal("no availability-aware intrinsic rejection was tested")
	}
	t.Logf("checked %d intrinsic rejection families", checked)
}

func TestRecoveryAvailabilityFactsMatchFrozenSchemas(t *testing.T) {
	checked := 0
	for _, fact := range recoveryHostFacts(t) {
		name, ok := strings.CutPrefix(fact.Name, "paintedwolf.can_")
		if !ok {
			continue
		}
		checked++
		key := strings.TrimPrefix(fact.Name, "paintedwolf.")
		for _, offered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", name, offered), func(t *testing.T) {
				names := []string{"different_tool"}
				if offered {
					names[0] = name
				}
				ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names))
				names[0] = "later_tool"
				gc := oar.NewGuardContext()
				gc.ObservationData = map[string]any{key: !offered}
				tools.RegisterRecoveryFacts(ctx, gc)
				testutil.FailErr(t, "publish availability", gc.Ensure(fact.Name))
				act, err := oar.ProjectActivation(gc)
				testutil.FailErr(t, "ProjectActivation", err)
				if act[fact.Name] != offered {
					t.Fatalf("%s did not follow its frozen schema membership (got %v, want %v)", fact.Name, act[fact.Name], offered)
				}
				if len(gc.ObservationData) != 1 {
					t.Fatal("unrequested recovery facts were materialized")
				}
			})
		}
	}
	if checked == 0 {
		t.Fatal("no declared recovery availability fact was tested")
	}
}

func recoveryHostFacts(t *testing.T) []oar.HostFactDecl {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "lycaon/config/packs/painted-wolf/platform/host/anchors/oar-profile.yaml"))
	testutil.FailErr(t, "read published recovery facts", err)
	doc, err := oar.ParseEngineDeclaration(raw)
	testutil.FailErr(t, "load published recovery facts", err)
	return doc.HostFacts
}

func TestBinaryReadRecoveryRequiresOfferedViewerAndSupportedFormat(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, supported := range []bool{false, true} {
		for _, offered := range [][]string{nil, {}, {"view_image"}, {"command"}, {"view_image", "command"}} {
			t.Run(fmt.Sprintf("supported=%v/offered=%v", supported, offered), func(t *testing.T) {
				ctx := t.Context()
				if offered != nil {
					ctx = toolreach.WithRequest(ctx, toolreach.Offered(offered).WithPrograms(func(string) bool { return true }))
				}
				err := bp.RejectObservation(ctx, "read", "fixture", nil, &toolrejection.ToolReject{Code: policycode.ReadBinaryDenied, Data: map[string]any{
					"path": "asset", "bytes": 4, "reason": "binary", "workspace_image_supported": supported,
					"can_view_image": true, "can_stat": true,
				}})
				refusal, ok := guidance.RefusalFromError(err)
				if !ok || refusal.Copy == nil {
					t.Fatalf("missing OAR recovery: %v", err)
				}
				fix := refusal.Copy["fix"]
				viewer := supported && slices.Contains(offered, "view_image")
				if strings.Contains(fix, "`view_image(") != viewer {
					t.Fatalf("incorrect viewer remedy: %s", fix)
				}
				if strings.Contains(fix, "perceive") {
					t.Fatalf("recovery overclaimed evidence: %s", fix)
				}
			})
		}
	}
}

func TestNextStepsRulesRenderNonEmptyRemediesWithoutReach(t *testing.T) {
	repoRoot := testutil.CheckoutRoot(t)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "LoadEffectivePolicy", err)

	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load recovery catalogue", err)
	checked := 0
	for _, code := range slices.Sorted(maps.Keys(cfg.HintCodes)) {
		entry := cfg.HintCodes[code]
		rule, ok := rs.Get(code)
		if !ok || rule == nil || rule.NextSteps == nil {
			continue
		}
		for _, scenario := range entry.Scenarios {
			t.Run(code+"/"+scenario.ID, func(t *testing.T) {
				vars := guidance.ScenarioVars(entry, scenario)
				gc := oar.NewGuardContext()
				gc.ObservationData = maps.Clone(vars)
				if wl, _ := vars["worker_leg"].(bool); wl {
					gc.Session.WorkerLeg = true
				}
				tool, _ := vars["tool"].(string)
				if tool == "" && len(entry.Tools) > 0 {
					tool = entry.Tools[0]
				}
				gc.ObserveToolCall(tool, nil)
				steps := oar.ResolveNextSteps(t.Context(), rule, gc)
				testutil.FailErr(t, code+"/"+scenario.ID+" ResolveNextSteps", steps.Err)
				if len(steps.Calls) != 0 {
					t.Fatalf("%s/%s: unexpected reachable calls without reach: %+v", code, scenario.ID, steps.Calls)
				}
				facts := oarcopy.BindWords(entry.Reasons, oarcopy.FactsFromData(vars))
				withPlaceholder := maps.Clone(facts)
				withPlaceholder[oar.NextStepsFact] = "NEXT_STEP_PLACEHOLDER"
				facts[oar.NextStepsFact] = steps.Text
				for _, field := range []struct {
					name string
					raw  string
				}{
					{"fix", rule.Copy.Fix},
					{"instead", rule.Copy.Instead},
				} {
					if strings.TrimSpace(field.raw) == "" {
						continue
					}
					if !strings.Contains(oarcore.RenderCopy(field.raw, withPlaceholder), "NEXT_STEP_PLACEHOLDER") {
						continue
					}
					got := strings.TrimSpace(oarcore.RenderCopy(field.raw, facts))
					if got == "" {
						t.Fatalf("%s/%s: %s rendered empty when reach is empty", code, scenario.ID, field.name)
					}
					if strings.HasPrefix(got, "Then ") || strings.HasPrefix(got, "Otherwise ") {
						t.Fatalf("%s/%s: %s starts with dangling connector when reach is empty: %q", code, scenario.ID, field.name, got)
					}
					checked++
				}
			})
		}
	}
	if checked == 0 {
		t.Fatal("no next-steps remedy field was rendered")
	}
}
