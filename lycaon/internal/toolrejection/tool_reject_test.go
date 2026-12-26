package toolrejection

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// filled gives every exported field of a value something that can be changed.
func filled(typ reflect.Type) reflect.Value {
	out := reflect.New(typ).Elem()
	switch typ.Kind() {
	case reflect.Interface:
		if typ.NumMethod() == 0 {
			out.Set(reflect.ValueOf(map[string]any{"list": []string{"a"}, "rows": []map[string]any{{"b": []int{1}}}}))
		}
	case reflect.Pointer:
		out.Set(reflect.New(typ.Elem()))
		out.Elem().Set(filled(typ.Elem()))
	case reflect.Map:
		out.Set(reflect.MakeMap(typ))
		out.SetMapIndex(filled(typ.Key()), filled(typ.Elem()))
	case reflect.Slice:
		out.Set(reflect.Append(out, filled(typ.Elem())))
	case reflect.Struct:
		for i := range typ.NumField() {
			if typ.Field(i).IsExported() {
				out.Field(i).Set(filled(typ.Field(i).Type))
			}
		}
	case reflect.String:
		out.SetString("a")
	default:
	}
	return out
}

// changeable lists every map, list and pointer an exported field leads to.
func changeable(value reflect.Value, at string, out map[uintptr]string) {
	switch value.Kind() {
	case reflect.Interface:
		changeable(value.Elem(), at, out)
	case reflect.Pointer:
		if !value.IsNil() {
			out[value.Pointer()] = at
			changeable(value.Elem(), at, out)
		}
	case reflect.Map:
		out[value.Pointer()] = at
		for entries := value.MapRange(); entries.Next(); {
			changeable(entries.Value(), fmt.Sprintf("%s[%v]", at, entries.Key()), out)
		}
	case reflect.Slice:
		if value.Len() > 0 {
			out[value.Pointer()] = at
		}
		for i := range value.Len() {
			changeable(value.Index(i), fmt.Sprintf("%s[%d]", at, i), out)
		}
	case reflect.Struct:
		for i := range value.NumField() {
			if value.Type().Field(i).IsExported() {
				changeable(value.Field(i), at+"."+value.Type().Field(i).Name, out)
			}
		}
	default:
	}
}

// TestCloneSharesNothingThatCanChange ranges over the fields a refusal has.
func TestCloneSharesNothingThatCanChange(t *testing.T) {
	t.Parallel()
	original, _ := filled(reflect.TypeFor[ToolReject]()).Addr().Interface().(*ToolReject)
	clone := original.Clone()
	if !reflect.DeepEqual(original, clone) {
		t.Fatalf("the copy differs: %+v, want %+v", clone, original)
	}
	kept, copied := map[uintptr]string{}, map[uintptr]string{}
	changeable(reflect.ValueOf(original).Elem(), "ToolReject", kept)
	changeable(reflect.ValueOf(clone).Elem(), "ToolReject", copied)
	if len(kept) < 5 {
		t.Fatalf("only %d places to change", len(kept))
	}
	for address, at := range copied {
		if _, shared := kept[address]; shared {
			t.Errorf("%s is shared with the original", at)
		}
	}
}

func TestAsToolRejectReturnsIsolatedCopies(t *testing.T) {
	t.Parallel()
	original := &ToolReject{
		Data: map[string]any{
			"path": "a",
			"list": []string{"x", "y"},
			"nested": map[string]any{
				"items": []string{"inner"},
			},
		},
		ProtectedRedirect: &ProtectedRedirect{
			References: []string{"ref-1"},
		},
	}
	err := fmt.Errorf("wrapped: %w", original)
	first := AsToolReject(err)
	second := AsToolReject(err)
	if first == nil || second == nil {
		t.Fatal("AsToolReject returned nil")
	}
	first.Data["path"] = "mutated"
	first.Data["list"].([]string)[0] = "changed"
	first.Data["nested"].(map[string]any)["items"].([]string)[0] = "changed"
	first.ProtectedRedirect.References[0] = "changed"

	if second.Data["path"] != "a" || second.Data["list"].([]string)[0] != "x" ||
		second.Data["nested"].(map[string]any)["items"].([]string)[0] != "inner" ||
		second.ProtectedRedirect.References[0] != "ref-1" {
		t.Fatalf("mutating first copy changed second copy: %+v", second)
	}
	if original.Data["path"] != "a" || original.Data["list"].([]string)[0] != "x" ||
		original.Data["nested"].(map[string]any)["items"].([]string)[0] != "inner" ||
		original.ProtectedRedirect.References[0] != "ref-1" {
		t.Fatalf("mutating first copy changed original error: %+v", original)
	}
}

func TestAmendedErrorsKeepTheirCause(t *testing.T) {
	t.Parallel()
	raised := &ToolReject{Data: map[string]any{"path": "a"}}
	wrapped := fmt.Errorf("while reading: %w", raised)
	other := errors.New("other failure")
	joined := errors.Join(other, raised)
	for _, tc := range []struct {
		name    string
		err     error
		direct  bool
		wrapped bool
		other   error
	}{
		{name: "direct", err: raised, direct: true},
		{name: "wrapped", err: wrapped, wrapped: true},
		{name: "joined", err: joined, wrapped: true, other: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject, amended := Amend(tc.err)
			reject.Data["line"] = 1
			if !reflect.DeepEqual(AsToolReject(amended), reject) {
				t.Errorf("%v is not read through its copy", amended)
			}
			if tc.direct && amended != reject { //nolint:errorlint // Verifies direct outer error identity without unwrapping.
				t.Errorf("direct refusal was wrapped: %T", amended)
			}
			if tc.wrapped && amended == reject { //nolint:errorlint // Verifies wrapped outer error is not replaced directly.
				t.Errorf("wrapped/joined refusal lost its outer error")
			}
			if tc.wrapped && !errors.Is(amended, raised) {
				t.Errorf("%v lost its raised refusal", amended)
			}
			if tc.other != nil && !errors.Is(amended, tc.other) {
				t.Errorf("%v lost its joined sibling error", amended)
			}
		})
	}
	if _, changed := raised.Data["line"]; changed {
		t.Error("the raised refusal was changed")
	}
	plain := errors.New("plain")
	if reject, amended := Amend(plain); reject != nil || !errors.Is(amended, plain) {
		t.Errorf("an error without a refusal became %v", amended)
	}
}
