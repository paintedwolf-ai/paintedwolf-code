package obligation

import (
	"reflect"
	"testing"
	"time"
)

// A plan is empty exactly when no field is set: setting any one field,
// enumerated by reflection so a field added later is covered, makes it
// non-empty, and empty lists stay empty.
func TestPlanEmptyCoversEveryField(t *testing.T) {
	if !(Plan{}).Empty() || !(Plan{ChangedPaths: []string{}, DeletedPaths: []string{}}).Empty() {
		t.Fatal("an unset plan is not empty")
	}
	typ := reflect.TypeOf(Plan{})
	for i := range typ.NumField() {
		var plan Plan
		setFieldNonZero(t, reflect.ValueOf(&plan).Elem().Field(i))
		if plan.Empty() {
			t.Fatalf("a plan setting %s reads as empty", typ.Field(i).Name)
		}
	}
}

func setFieldNonZero(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		setFieldNonZero(t, s.Index(0))
		v.Set(s)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Unix(1, 0)))
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				setFieldNonZero(t, v.Field(i))
				return
			}
		}
		t.Fatalf("struct %s has no exported field", v.Type())
	default:
		t.Fatalf("no non-zero value for kind %s", v.Kind())
	}
}
