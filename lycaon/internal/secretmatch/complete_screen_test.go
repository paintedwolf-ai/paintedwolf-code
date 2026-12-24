package secretmatch

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// endsAfter is a request that ends once it was asked a number of times.
type endsAfter struct {
	context.Context
	asks  int
	ended chan struct{}
}

func (c *endsAfter) Err() error {
	if c.asks > 0 {
		c.asks--
		return nil
	}
	select {
	case <-c.ended:
	default:
		close(c.ended)
	}
	return context.Canceled
}

func (c *endsAfter) Done() <-chan struct{} {
	_ = c.Err()
	return c.ended
}

// Every method of the matcher that takes a request gives the answer of a full
// screen, or an error, wherever the request ends.
func TestAScreenIsCompleteOrAnError(t *testing.T) {
	const found = "orchard-found-value-7c1d"
	m := harvestMatcher(t, HarvestedValue{Name: "TOKEN", Container: ".env", Secret: found, Fingerprint: "sf1_found"})
	m.SetIgnoredSource(func(context.Context) map[SecretFingerprint]bool { return nil })
	const window = 2 << 10
	m.SetScreenWindow(window, 256)
	text := strings.Repeat("a line with "+found+" in it\n", 60) + "aws_key = " + plantAWS + "\n"
	screen := func(ctx context.Context, method reflect.Method) ([]reflect.Value, bool) {
		// A remembered answer would hide an unfinished scan.
		m.screenCache, m.ocr.cache = nil, nil
		out := &bytes.Buffer{}
		given := map[reflect.Type]any{
			reflect.TypeFor[context.Context]():            ctx,
			reflect.TypeFor[string]():                     text,
			reflect.TypeFor[SecretFingerprint]():          m.fingerprinter.Fingerprint(text),
			reflect.TypeFor[io.Reader]():                  strings.NewReader(text),
			reflect.TypeFor[io.Writer]():                  out,
			reflect.TypeFor[StreamPolicy]():               StreamPolicy{ManagedEchoes: true},
			reflect.TypeFor[StreamBounds]():               StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 64 << 20, DetectorWork: 1 << 36},
			reflect.TypeFor[map[SecretFingerprint]bool](): map[SecretFingerprint]bool{},
		}
		reader := method.Type.NumIn() > 2 && method.Type.In(2) == reflect.TypeFor[io.Reader]()
		args := []reflect.Value{reflect.ValueOf(m)}
		for i := 1; i < method.Type.NumIn(); i++ {
			kind := method.Type.In(i)
			label := i+1 < method.Type.NumIn() && method.Type.In(i+1) == kind || reader
			if kind == reflect.TypeFor[string]() && label {
				args = append(args, reflect.ValueOf("note"))
			} else if value, ok := given[kind]; ok && value != nil {
				args = append(args, reflect.ValueOf(value))
			} else if kind.Kind() == reflect.Func || kind.Kind() == reflect.Interface {
				args = append(args, reflect.Zero(kind))
			} else {
				t.Fatalf("%s takes a %s, which this test does not provide", method.Name, kind)
			}
		}
		results := method.Func.Call(args)
		failed := false
		if n := len(results); n > 0 && results[n-1].Type() == reflect.TypeFor[error]() {
			failed = !results[n-1].IsNil()
		}
		return append(results, reflect.ValueOf(out.String())), failed
	}

	matcher, screened := reflect.TypeOf(m), 0
	for i := range matcher.NumMethod() {
		method := matcher.Method(i)
		if method.Type.NumIn() < 2 || method.Type.In(1) != reflect.TypeFor[context.Context]() || method.Type.NumOut() == 0 || method.Type.Out(0) == reflect.TypeFor[context.Context]() {
			continue
		}
		screened++
		t.Run(method.Name, func(t *testing.T) {
			full, failed := screen(t.Context(), method)
			if failed {
				t.Fatal("a full screen failed")
			}
			for _, result := range full {
				answer := result.Interface()
				if hits, ok := answer.([]Match); ok {
					answer = RedactMatches(text, hits)
				}
				if masked, ok := answer.(string); ok && (strings.Contains(masked, found) || strings.Contains(masked, plantAWS)) {
					t.Fatal("a full screen left a secret in the text")
				}
			}
			ended, end := context.WithCancel(t.Context())
			end()
			late, stop := context.WithDeadline(t.Context(), time.Unix(0, 0))
			defer stop()
			requests := map[string]context.Context{"canceled": ended, "late": late, "missing": nil}
			for asks := 0; ; asks++ {
				request := &endsAfter{Context: t.Context(), asks: asks, ended: make(chan struct{})}
				results, failed := screen(request, method)
				if !failed && !sameAnswer(results, full) {
					t.Fatalf("a request that ended after %d checks got another answer and no error", asks)
				}
				if request.asks > 0 {
					break
				}
			}
			for name, request := range requests {
				if results, failed := screen(request, method); !failed && !sameAnswer(results, full) {
					t.Errorf("a %s request got another answer and no error", name)
				}
			}
		})
	}
	if screened == 0 {
		t.Fatal("the matcher has no screens")
	}
}

func sameAnswer(a, b []reflect.Value) bool {
	for i := range a {
		if !reflect.DeepEqual(a[i].Interface(), b[i].Interface()) {
			return false
		}
	}
	return true
}

// Many matches in one text are fused and grouped as each pair of them says.
func TestEvidencePassesAgreeWithEveryPair(t *testing.T) {
	const spans = 60
	var hits []Match
	for i := range spans {
		start := i * 7 % 90
		hit := Match{Start: start, End: start + 1 + i%9, RuleID: "rule", Source: SourceShapeRule, NonDisclosable: i%11 == 0}
		if i%4 == 0 {
			hit.RuleID, hit.Source, hit.VarName, hit.Reference = ManagedRuleID, SourceRememberedMatch, string(rune('A'+i%26)), "ref"
		}
		hits = append(hits, hit)
	}
	fused, err := fuseEvidence(hits, nil)
	testutil.FailErr(t, "fuse", err)
	for i, hit := range hits {
		protected := false
		var binding *Match
		for j := range hits {
			if !overlaps(hit, hits[j]) {
				continue
			}
			protected = protected || hits[j].NonDisclosable
			if hit.Source == SourceShapeRule && IsManagedRule(hits[j].RuleID) && (binding == nil || compareBinding(hits[j], *binding) < 0) {
				binding = &hits[j]
			}
		}
		want := hit
		want.NonDisclosable = protected
		if binding != nil {
			want.VarName, want.Reference = binding.VarName, binding.Reference
		}
		if fused[i] != want {
			t.Errorf("match %d became %+v, want %+v", i, fused[i], want)
		}
	}
	kept := dedupeOverlaps(fused)
	for i := range kept {
		for j := range i {
			if overlaps(kept[i], kept[j]) {
				t.Errorf("kept overlapping matches %+v and %+v", kept[j], kept[i])
			}
		}
	}
}
