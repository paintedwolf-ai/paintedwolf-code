package oar

import (
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestInstalledPublisherSourceAndAnchorIsolation checks authority enforcement
// at the publisher boundary. Actual producers are exercised separately.
func TestInstalledPublisherSourceAndAnchorIsolation(t *testing.T) {
	t.Parallel()
	decl := InstalledEngineDeclaration()
	if decl == nil {
		t.Fatal("installed OAR engine declaration is nil")
	}
	env, err := decl.Environment()
	testutil.FailErr(t, "resolve OAR environment", err)
	bindings, err := HostBindings(decl)
	testutil.FailErr(t, "assemble OAR host bindings", err)

	review := make(map[string]bool)
	for _, fact := range decl.HostFacts {
		if fact.ReviewDetail != "" {
			review[fact.Name] = true
		}
	}
	allAnchors := bindings.Anchors()
	factNames := make([]string, 0, len(env.Facts))
	for name := range env.Facts {
		factNames = append(factNames, name)
	}
	sort.Strings(factNames)

	sources := make(map[string]struct{})
	for _, name := range factNames {
		for _, reg := range bindings.FactBindings(name) {
			sources[reg.Source.Symbol] = struct{}{}
		}
	}
	if len(sources) < 2 {
		t.Fatal("need distinct registered publishers to exercise source isolation")
	}
	scopedRejectedCount := 0

	for _, name := range factNames {
		factDecl := env.Facts[name]
		regs := bindings.FactBindings(name)
		if len(regs) == 0 {
			t.Errorf("declared OAR fact %q has no binding to exercise", name)
			continue
		}
		for _, reg := range regs {
			if review[name] {
				if reg.Source.Symbol != ReviewDetailSourceSymbol || !slices.Contains(reg.Applicability.Anchors, AnchorToolRejected) || slices.Contains(reg.Applicability.Anchors, AnchorToolPreInvoke) || reg.Applicability.AllApplicableAnchors {
					t.Errorf("%s has invalid review anchors: %+v", name, reg.Applicability)
				}
			}
			applicableAnchor := allAnchors[0]
			if !reg.Applicability.AllApplicableAnchors && len(reg.Applicability.Anchors) > 0 {
				applicableAnchor = reg.Applicability.Anchors[0]
			}
			pub, err := bindings.NewPublisher(EvaluationContext{Anchor: applicableAnchor})
			testutil.FailErr(t, "NewPublisher "+name, err)

			for other := range sources {
				if other == reg.Source.Symbol {
					continue
				}
				wrong, err := pub.forSource(other)
				testutil.FailErr(t, "registered publisher "+other, err)
				if err := publishSampleTypedFact(wrong, name, factDecl.Type); err == nil || pub.Present(name) {
					t.Fatalf("publisher %q could write %q bound to %q", other, name, reg.Source.Symbol)
				}
			}
			srcPub, err := pub.forSource(reg.Source.Symbol)
			testutil.FailErr(t, "forSource "+name, err)
			if err := publishSampleTypedFact(srcPub, name, factDecl.Type); err != nil {
				t.Errorf("fact %q failed publish at %s: %v", name, applicableAnchor, err)
			}
			proj := pub.Project()
			if _, present := proj[name]; !present {
				t.Errorf("fact %q missing from publisher projection after publish at %s", name, applicableAnchor)
			}

			// Verify excluded anchor rejects publication for anchor-scoped facts.
			if !reg.Applicability.AllApplicableAnchors && len(regs) == 1 {
				for _, excluded := range allAnchors {
					if slices.Contains(reg.Applicability.Anchors, excluded) {
						continue
					}
					exclPub, err := bindings.NewPublisher(EvaluationContext{Anchor: excluded})
					testutil.FailErr(t, "NewPublisher excluded "+name, err)
					srcPub, err := exclPub.forSource(reg.Source.Symbol)
					testutil.FailErr(t, "forSource excluded "+name, err)
					if err := publishSampleTypedFact(srcPub, name, factDecl.Type); err == nil {
						t.Errorf("anchor-scoped fact %q must be rejected at excluded anchor %s", name, excluded)
					} else {
						scopedRejectedCount++
					}
					break
				}
			}
		}
	}

	t.Logf("checked publisher authority for all %d declared OAR facts across %d producer families (excluded-anchor rejections verified=%d)",
		len(factNames), len(sources), scopedRejectedCount)
}

func publishSampleTypedFact(sp *SourcePublisher, name string, typ oarcore.FactType) error {
	switch typ {
	case oarcore.TypeBool:
		return PublishFact(sp, NewFactKey[bool](name, oarcore.TypeBool), true)
	case oarcore.TypeInt:
		return PublishFact(sp, NewFactKey[int64](name, oarcore.TypeInt), int64(1))
	case oarcore.TypeDouble:
		return PublishFact(sp, NewFactKey[float64](name, oarcore.TypeDouble), 0.5)
	case oarcore.TypeString:
		return PublishFact(sp, NewFactKey[string](name, oarcore.TypeString), "sample")
	case oarcore.TypeListString:
		return PublishFact(sp, NewFactKey[[]string](name, oarcore.TypeListString), []string{"sample"})
	case oarcore.TypeListMap:
		return PublishFact(sp, NewFactKey[[]map[string]any](name, oarcore.TypeListMap), []map[string]any{{"k": "v"}})
	case oarcore.TypeMap:
		return PublishFact(sp, NewFactKey[map[string]any](name, oarcore.TypeMap), map[string]any{"k": "v"})
	default:
		return fmt.Errorf("unsupported OAR fact type %q for %s", typ, name)
	}
}

func TestPublisherAbsenceAndPresence(t *testing.T) {
	t.Parallel()
	t.Run("absence_zero_distinct_and_required_semantics", func(t *testing.T) {
		t.Parallel()
		decl := &EngineDeclaration{
			Host: "acme",
			ProfileMap: AnchorProfileMap{
				Version: "1.0",
				Core:    map[string]string{CoreAnchorToolPreInvoke: "acme.pre"},
				Unsupported: []string{
					CoreAnchorToolPostInvoke, CoreAnchorToolHandler,
					CoreAnchorAgentPostTurn, CoreAnchorAgentFinalize,
					CoreAnchorModelInput, CoreAnchorModelOutput, CoreAnchorModelToolResult,
				},
			},
			ExpressionNodesMax: 64,
			HostFacts: []HostFactDecl{
				{Name: "acme.opt_count", Type: "int"},
				{Name: "acme.req_label", Type: "string"},
			},
		}
		env, err := decl.Environment()
		testutil.FailErr(t, "resolve synthetic absence env", err)

		optKey := NewFactKey[int64]("acme.opt_count", oarcore.TypeInt)
		reqKey := NewFactKey[string]("acme.req_label", oarcore.TypeString)
		set, err := AssembleBindings(env, []BindingRegistration{
			ScalarBinding(optKey, FactSource{Symbol: "acme.src", Kind: SourceTypedEvent}, FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
			ScalarBinding(reqKey, FactSource{Symbol: "acme.src", Kind: SourceTypedEvent}, FactApplicability{AllApplicableAnchors: true}, CaptureOccurrence, AbsenceRequired, AuthorityAuthoritative),
		}, AssemblyOptions{RequireComplete: false})
		testutil.FailErr(t, "assemble absence bindings", err)

		pub, err := set.NewPublisher(EvaluationContext{Anchor: "acme.pre"})
		testutil.FailErr(t, "new publisher", err)
		if pub.Present("acme.opt_count") {
			t.Fatal("unpublished explicit-zero-distinct fact must report Present=false")
		}
		if err := pub.ValidateRequired(); err == nil {
			t.Fatal("ValidateRequired must fail when acme.req_label is absent")
		}

		src, err := pub.forSource("acme.src")
		testutil.FailErr(t, "forSource", err)
		testutil.FailErr(t, "publish explicit zero", PublishFact(src, optKey, int64(0)))
		testutil.FailErr(t, "publish required label", PublishFact(src, reqKey, "present"))

		if !pub.Present("acme.opt_count") {
			t.Fatal("explicit zero publication must report Present=true")
		}
		testutil.FailErr(t, "ValidateRequired after publish", pub.ValidateRequired())
		proj := pub.Project()
		if proj["acme.opt_count"] != int64(0) || proj["acme.req_label"] != "present" {
			t.Fatalf("unexpected projected values: %+v", proj)
		}
	})

}
