package reach_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/reach"
	"github.com/lycaon/lycaon/internal/testutil"
)

func emitterSpec() reach.EmitterSpec {
	return reach.EmitterSpec{
		Registry: "registry.json",
		Policies: "packs",
		Data:     []string{"rules"},
		Facts:    "facts.yaml",
		Anchors:  "anchors.yaml",
		Plumbing: []string{"facts/declarations.go"},
		Derived:  []string{"paintedwolf.derived_"},
	}
}

func TestRunReportsWhatTheProductNeverEmits(t *testing.T) {
	root, err := filepath.Abs("testdata/emitters")
	testutil.FailErr(t, "filepath.Abs failed", err)
	emitters, err := reach.LoadEmitters(root, emitterSpec())
	testutil.FailErr(t, "load emitters", err)
	got, err := reach.Run(reach.Config{
		Dir:      filepath.Join(root, "mod"),
		Patterns: []string{"./cmd/..."},
		GOOS:     []string{"linux", "darwin"},
		Report:   regexp.MustCompile(`^example\.com/emitters/`),
		Product:  []string{"./cmd/app"},
		Emitters: emitters,
	})
	testutil.FailErr(t, "reach.Run failed", err)
	var keys []string
	for _, f := range got {
		switch f.Kind {
		case reach.KindUnemittedCode, reach.KindUnproducedFact, reach.KindUnfiredAnchor:
			keys = append(keys, f.Kind+" "+f.Key)
		}
	}
	sort.Strings(keys)
	want := []string{
		"unemitted-code DEAD_CODE",
		"unemitted-code ECHOED",
		"unemitted-code ONLY_COMPARED",
		"unemitted-code TOOL_ONLY_CODE",
		"unemitted-code UNFIRED_POLICY",
		"unfired-anchor anchor.unfired",
		"unproduced-fact paintedwolf.declared_only",
		"unproduced-fact paintedwolf.never_field",
		"unproduced-fact paintedwolf.table_compared",
	}
	if len(keys) != len(want) {
		t.Fatalf("findings = %q, want %q", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("findings = %q, want %q", keys, want)
		}
	}
}

func TestRunRefusesEmittersWithoutProduct(t *testing.T) {
	root, err := filepath.Abs("testdata/emitters")
	testutil.FailErr(t, "filepath.Abs failed", err)
	emitters, err := reach.LoadEmitters(root, emitterSpec())
	testutil.FailErr(t, "load emitters", err)
	_, err = reach.Run(reach.Config{Dir: filepath.Join(root, "mod"), Patterns: []string{"./cmd/..."}, GOOS: []string{"linux"}, Emitters: emitters})
	if err == nil {
		t.Fatal("judged emitters without product roots")
	}
}

func TestLoadEmittersRefusesIncompleteDeclarations(t *testing.T) {
	root, err := filepath.Abs("testdata/emitters")
	testutil.FailErr(t, "filepath.Abs failed", err)
	for name, edit := range map[string]func(*reach.EmitterSpec){
		"missing registry": func(s *reach.EmitterSpec) { s.Registry = "absent.json" },
		"no policies":      func(s *reach.EmitterSpec) { s.Policies = "rules" },
		"no facts":         func(s *reach.EmitterSpec) { s.Facts = "anchors.yaml" },
		"no anchors":       func(s *reach.EmitterSpec) { s.Anchors = "facts.yaml" },
		"missing data":     func(s *reach.EmitterSpec) { s.Data = []string{"absent"} },
	} {
		spec := emitterSpec()
		edit(&spec)
		if _, err := reach.LoadEmitters(root, spec); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

func TestLoadEmittersTracksHostBindingHintCodes(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	write("registry.json", `{"hint_codes":{"FIRED_HINT":{"summary":"ok"},"UNFIRED_HINT":{"summary":"ok"}}}`)
	write("packs/platform/policy/FIRED_HINT.yaml", "spec_version: \"1.0\"\nid: FIRED_HINT\nkind: hint\nmessage: ok\n")
	write("packs/platform/host/bindings/fired.yaml", "'on': anchor.fired\neffect: inform\nrender: coordinator-fired\nhint_code: FIRED_HINT\n")
	write("packs/platform/host/bindings/unfired.yaml", "'on': anchor.unfired\neffect: inform\nrender: coordinator-unfired\nhint_code: UNFIRED_HINT\n")
	write("packs/platform/host/bindings/template.yaml", "'on': anchor.fired\neffect: inform\nrender: coordinator-tpl\n")
	write("facts.yaml", "host_facts:\n  - name: paintedwolf.f\n")
	write("anchors.yaml", "anchors:\n  - id: anchor.fired\n  - id: anchor.unfired\n")
	write("mod/go.mod", "module example.com/bindings\n\ngo 1.24\n")
	write("mod/cmd/app/main.go", "package main\n\nfunc main() { println(\"anchor.fired\") }\n")

	emitters, err := reach.LoadEmitters(dir, reach.EmitterSpec{
		Registry: "registry.json",
		Policies: "packs",
		Facts:    "facts.yaml",
		Anchors:  "anchors.yaml",
	})
	testutil.FailErr(t, "load emitters with host bindings", err)

	got, err := reach.Run(reach.Config{
		Dir:      filepath.Join(dir, "mod"),
		Patterns: []string{"./cmd/..."},
		GOOS:     []string{"linux"},
		Report:   regexp.MustCompile(`^example\.com/bindings/`),
		Product:  []string{"./cmd/app"},
		Emitters: emitters,
	})
	testutil.FailErr(t, "reach.Run failed", err)

	var unemitted, unfired []string
	for _, f := range got {
		switch f.Kind {
		case reach.KindUnemittedCode:
			unemitted = append(unemitted, f.Key)
		case reach.KindUnfiredAnchor:
			unfired = append(unfired, f.Key)
		}
	}
	sort.Strings(unemitted)
	sort.Strings(unfired)
	if len(unemitted) != 1 || unemitted[0] != "UNFIRED_HINT" {
		t.Fatalf("unemitted codes = %q, want [UNFIRED_HINT] (all findings: %v)", unemitted, got)
	}
	if len(unfired) != 1 || unfired[0] != "anchor.unfired" {
		t.Fatalf("unfired anchors = %q, want [anchor.unfired] (all findings: %v)", unfired, got)
	}
}

func writeCompatibilityCatalog(write func(string, string)) {
	write("registry.json", `{"hint_codes":{"LIVE_HINT":{"summary":"ok"}}}`)
	write("anchors.yaml", "anchors:\n  - id: anchor.live\n")
	write("packs/demo/policy/LIVE_HINT.yaml", "spec_version: \"1.0\"\nid: LIVE_HINT\nkind: hint\nmessage: ok\n")
	write("packs/demo/facts.yaml", `host_facts:
  - name: paintedwolf.callable
    type: int
  - name: paintedwolf.callable_dropped
    type: int
  - name: paintedwolf.callable_nil
    type: int
  - name: paintedwolf.callable_logged
    type: int
  - name: paintedwolf.property
    type: int
  - name: paintedwolf.property_nil
    type: int
  - name: paintedwolf.property_other
    type: int
  - name: paintedwolf.scalar
    type: int
  - name: paintedwolf.optional
    type: int
  - name: paintedwolf.published
    type: int
  - name: paintedwolf.recovered
    type: int
  - name: paintedwolf.computed
    type: int
  - name: paintedwolf.logged
    type: int
  - name: paintedwolf.imitation
    type: int
  - name: paintedwolf.logged_builder
    type: int
  - name: paintedwolf.method
    type: int
  - name: paintedwolf.truncated
    type: int
  - name: paintedwolf.nil_compute
    type: int
  - name: paintedwolf.nil_reader
    type: int
  - name: paintedwolf.discarded
    type: int
  - name: paintedwolf.unused
    type: int
  - name: paintedwolf.generated_only_active
    type: string
    diagnostic: true
  - name: paintedwolf.real_published
    type: string
    diagnostic: true
  - name: paintedwolf.compat_valid
    type: string
    diagnostic: true
    compatibility_only: true
  - name: paintedwolf.compat_non_diag
    type: string
    compatibility_only: true
  - name: paintedwolf.compat_stale_produced
    type: string
    diagnostic: true
    compatibility_only: true
`)
}

func writeCompatibilityProgram(write func(string, string), providers string) {
	write("mod/go.mod", "module example.com/compat\n\ngo 1.24\n")
	write("mod/facts/fact_keys.generated.go", `package facts

type FactKey[T any] struct { Name string }
func NewFactKey[T any](name string) FactKey[T] { return FactKey[T]{name} }
func NewProfileFactKey[T any](name, profile string) FactKey[T] { return FactKey[T]{name} }

var (
	KeyGeneratedOnlyActive = "paintedwolf.generated_only_active"
	KeyCompatValid         = "paintedwolf.compat_valid"
	Scalar = NewFactKey[int]("paintedwolf.scalar")
	Optional = NewProfileFactKey[int]("paintedwolf.optional", "demo")
	Published = NewFactKey[int]("paintedwolf.published")
	Recovered = NewFactKey[int]("paintedwolf.recovered")
	Computed = NewFactKey[int]("paintedwolf.computed")
	Logged = NewFactKey[int]("paintedwolf.logged")
	LoggedBuilder = NewFactKey[int]("paintedwolf.logged_builder")
	Method = NewFactKey[int]("paintedwolf.method")
	Truncated = NewFactKey[int]("paintedwolf.truncated")
	Imitation = NewFactKey[int]("paintedwolf.imitation")
	NilCompute = NewFactKey[int]("paintedwolf.nil_compute")
	NilReader = NewFactKey[int]("paintedwolf.nil_reader")
	Discarded = NewFactKey[int]("paintedwolf.discarded")
	Unused = NewFactKey[int]("paintedwolf.unused")
)
`)
	write("mod/toolcontract/props.go", `package toolcontract
import "slices"
type ToolPropertyBinding struct { FactName string; Read func() int }
var toolPropertyBindings = []ToolPropertyBinding{
	{"paintedwolf.property", func() int { return 2 }},
	{"paintedwolf.property_nil", nil},
}
var Other = []ToolPropertyBinding{{"paintedwolf.property_other", func() int { return 1 }}}
func ToolPropertyBindings() []ToolPropertyBinding { return slices.Clone(toolPropertyBindings) }
`)
	write("mod/facts/providers.go", providers)
	write("mod/cmd/app/main.go", `package main

import (
	"fmt"
	"example.com/compat/facts"
)

func PublishFact(out map[string]int, key facts.FactKey[int], value int) { println(key.Name) }
func main() {
	out := map[string]int{}
	facts.PublishFact(out, facts.Published, 1)
	facts.PublishRecoveryFact(out, facts.Recovered, 2)
	facts.RegisterRecoveryProvider(out, facts.Computed, func() int { return 3 })
	facts.RegisterRecoveryProvider(out, facts.NilCompute, nil)
	PublishFact(out, facts.Imitation, 4)
	facts.Run(out)
	fmt.Println(facts.LoggedOnly(), facts.Logged, out, "unused", "paintedwolf.unused")
	fmt.Println(map[string]any{"discarded": 2})
	m := map[string]string{
		"paintedwolf.real_published":        "ok",
		"paintedwolf.compat_stale_produced": "stale",
	}
	fmt.Println("anchor.live", "LIVE_HINT", m, facts.KeyGeneratedOnlyActive, facts.KeyCompatValid)
}
`)
}

func TestCompatibilityOnlyFactsReachability(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	const providers = `package facts
import "example.com/compat/toolcontract"
func buildToolPropertyIndexes() map[string]toolcontract.ToolPropertyBinding {
	out := make(map[string]toolcontract.ToolPropertyBinding)
	for _, b := range toolcontract.ToolPropertyBindings() { out[b.FactName] = b }
	return out
}
func bindToolProperty(p toolcontract.ToolPropertyBinding) binding { return binding{p.FactName,p.Read} }
func toolPropertyRegistrations() []binding {
	var list []binding
	for _, p := range buildToolPropertyIndexes() { list = append(list, bindToolProperty(p)) }
	return list
}
func publishToolPropertyBindings(out map[string]int) {
	println(len(toolcontract.Other))
	for _, p := range toolPropertyRegistrations() { if p.read != nil { out[p.name] = p.read() } }
}
func NewFunctionKey[T any](name string) FactKey[T] { return FactKey[T]{name} }
func CallableBinding[T ~int](key FactKey[T], f func() T) binding { return bindScalar(key, f) }
func hostFunctionRegistrations() []binding {
	var regs []binding
	CallableBinding(NewFunctionKey[int]("paintedwolf.callable_dropped"), func() int { return 1 })
	println(CallableBinding(NewFunctionKey[int]("paintedwolf.callable_logged"), func() int { return 1 }).name)
	for _, reg := range []binding{
		CallableBinding(NewFunctionKey[int]("paintedwolf.callable"), func() int { return 1 }),
		CallableBinding(NewFunctionKey[int]("paintedwolf.callable_nil"), nil),
	} {
		if len(reg.name) > 0 { regs = append(regs, reg) }
	}
	return regs
}
func buildHostBindingRegistrations() []binding { return append(hostTypedDomainBindings, hostFunctionRegistrations()...) }


type binding struct { name string; read func() int }
func bindScalar[T ~int](k FactKey[T], read func() T) binding {
	if read == nil { return binding{} }
	return binding{k.Name, func() int { return int(read()) }}
}
func bindOptionalScalar[T ~int](k FactKey[T], read func() (T, bool)) binding {
	return binding{k.Name, func() int { v, _ := read(); return int(v) }}
}
var hostTypedDomainBindings = allTypedDomainBindings()
func allTypedDomainBindings() []binding {
	var rows []binding
	rows = append(rows, build(5)...)
	rows = append(rows, truncated()...)
	return rows
}
func LoggedOnly() []binding {
	return []binding{bindScalar(LoggedBuilder, func() int { return 2 })}
}
func truncated() []binding {
	list := []binding{bindScalar(Truncated, func() int { return 3 })}
	return list[:0]
}
type observer struct{}
func (observer) PublishFact(k FactKey[int], n int) { println(k.Name, n) }
func Run(out map[string]int) {
	observer{}.PublishFact(Method, 0)
	publishToolPropertyBindings(out)
	for _, b := range buildHostBindingRegistrations() {
		if b.read != nil { out[b.name] = b.read() }
	}
}
func build(n int) []binding {
	bindScalar(Discarded, func() int { return n })
	return []binding{
		bindScalar(Scalar, func() int { return n }),
		bindOptionalScalar(Optional, func() (int, bool) { return n, true }),
		bindScalar(NilReader, nil),
	}
}
func PublishFact[T any](out map[string]T, k FactKey[T], v T) { out[k.Name] = v }
func PublishRecoveryFact[T any](out map[string]T, k FactKey[T], v T) { out[k.Name] = v }
func RegisterRecoveryProvider[T any](out map[string]T, k FactKey[T], compute func() T) {
	if compute != nil { out[k.Name] = compute() }
}
func unused() { PublishFact(map[string]int{}, Unused, 1) }
`
	writeCompatibilityCatalog(write)
	writeCompatibilityProgram(write, providers)

	emitters, err := reach.LoadEmitters(dir, reach.EmitterSpec{
		Registry: "registry.json",
		Policies: "packs",
		Facts:    "packs/demo/facts.yaml",
		Anchors:  "anchors.yaml",
		Plumbing: []string{"facts/fact_keys.generated.go"},
	})
	testutil.FailErr(t, "load emitters", err)

	cfg := reach.Config{
		Dir:      filepath.Join(dir, "mod"),
		Patterns: []string{"./cmd/..."},
		GOOS:     []string{"linux"},
		Report:   regexp.MustCompile(`^example\.com/compat/`),
		Product:  []string{"./cmd/app"},
		Emitters: emitters,
	}
	got, err := reach.Run(cfg)
	testutil.FailErr(t, "reach.Run", err)

	var keys []string
	for _, f := range got {
		switch f.Kind {
		case reach.KindUnproducedFact, reach.KindRetainedCompatibilityFact, reach.KindInvalidCompatibilityFact:
			keys = append(keys, f.Kind+" "+f.Key)
		}
	}
	sort.Strings(keys)
	want := []string{
		"invalid-compatibility-fact paintedwolf.compat_non_diag",
		"invalid-compatibility-fact paintedwolf.compat_stale_produced",
		"retained-compatibility-fact paintedwolf.compat_valid",
		"unproduced-fact paintedwolf.callable_dropped",
		"unproduced-fact paintedwolf.callable_logged",
		"unproduced-fact paintedwolf.callable_nil",
		"unproduced-fact paintedwolf.discarded",
		"unproduced-fact paintedwolf.generated_only_active",
		"unproduced-fact paintedwolf.imitation",
		"unproduced-fact paintedwolf.logged",
		"unproduced-fact paintedwolf.logged_builder",
		"unproduced-fact paintedwolf.method",
		"unproduced-fact paintedwolf.nil_compute",
		"unproduced-fact paintedwolf.nil_reader",
		"unproduced-fact paintedwolf.property_nil",
		"unproduced-fact paintedwolf.property_other",
		"unproduced-fact paintedwolf.truncated",
		"unproduced-fact paintedwolf.unused",
	}
	if len(keys) != len(want) {
		t.Fatalf("findings = %q, want %q", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("findings = %q, want %q", keys, want)
		}
	}

	// Leave the accessor, descriptor, and reader reachable. Logging the
	// descriptor instead of indexing it must remove its publication proof.
	write("mod/facts/providers.go", strings.Replace(providers, "out[b.FactName] = b", "println(b.FactName)", 1))
	withoutIndex, err := reach.Run(cfg)
	testutil.FailErr(t, "recheck uninstalled properties", err)
	for _, f := range withoutIndex {
		if f.Kind == reach.KindUnproducedFact && f.Key == "paintedwolf.property" {
			return
		}
	}
	t.Fatal("logging a descriptor without indexing it still counted as publication")
}

func TestLoadEmittersTracksHostPolicyPassages(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	write("registry.json", `{"hint_codes":{"HINT":{"summary":"ok"}}}`)
	write("packs/painted-wolf/platform/policy/HINT.yaml", "spec_version: \"1.0\"\nid: HINT\nkind: hint\nmessage: ok\n")
	write("packs/painted-wolf/platform/host/policy-passages.yaml", "paintedwolf.host_passage: \"ok\"\n")
	write("packs/other-pack/host/policy-passages.yaml", "paintedwolf.other_pack_passage: \"ignored\"\n")
	write("packs/painted-wolf/platform/other/policy-passages.yaml", "paintedwolf.non_host_passage: \"ignored\"\n")
	write("facts.yaml", "host_facts:\n  - name: paintedwolf.host_passage\n  - name: paintedwolf.other_pack_passage\n  - name: paintedwolf.non_host_passage\n")
	write("anchors.yaml", "anchors:\n  - id: anchor.one\n")
	write("mod/go.mod", "module example.com/passages\n\ngo 1.24\n")
	write("mod/cmd/app/main.go", "package main\n\nfunc main() { _ = \"HINT\"; _ = \"anchor.one\" }\n")

	emitters, err := reach.LoadEmitters(dir, reach.EmitterSpec{
		Registry: "registry.json",
		Policies: "packs",
		Facts:    "facts.yaml",
		Anchors:  "anchors.yaml",
	})
	testutil.FailErr(t, "load emitters", err)
	got, err := reach.Run(reach.Config{
		Dir:      filepath.Join(dir, "mod"),
		Patterns: []string{"./cmd/..."},
		GOOS:     []string{"linux"},
		Report:   regexp.MustCompile(`^example\.com/passages/`),
		Product:  []string{"./cmd/app"},
		Emitters: emitters,
	})
	testutil.FailErr(t, "reach.Run failed", err)
	unproduced := map[string]bool{}
	for _, f := range got {
		if f.Kind == reach.KindUnproducedFact {
			unproduced[f.Key] = true
		}
	}
	if unproduced["paintedwolf.host_passage"] {
		t.Errorf("painted-wolf/platform/host/policy-passages.yaml fact reported as unproduced: %v", got)
	}
	if !unproduced["paintedwolf.other_pack_passage"] {
		t.Errorf("other-pack/host/policy-passages.yaml fact was not reported as unproduced: %v", got)
	}
	if !unproduced["paintedwolf.non_host_passage"] {
		t.Errorf("non-host policy-passages.yaml fact was not reported as unproduced: %v", got)
	}
}
