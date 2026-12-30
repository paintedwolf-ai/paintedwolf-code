package catalog

import (
	"reflect"
	"testing"
)

// Every entry field a project row may not set, enumerated by reflection so a
// field added later is covered, makes the row more than enable-only; the
// project's own fields alone never do.
func TestEnableOnlyRowCoversEveryEntryField(t *testing.T) {
	enabled := true
	base := ScannerEntry{ID: "scanner", Enabled: &enabled}
	if !isEnableOnlyRow(base) {
		t.Fatal("a row setting only its ID and enabled flag is not enable-only")
	}
	// Independently list the only entry fields a project row may set so a
	// production change to projectRowFields cannot silently weaken this check.
	allowed := map[string]bool{"ID": true, "Enabled": true}
	for _, field := range reflect.VisibleFields(reflect.TypeOf(base)) {
		if allowed[field.Name] || field.Tag.Get("yaml") == "-" {
			continue
		}
		row := base
		setNonZero(t, reflect.ValueOf(&row).Elem().FieldByIndex(field.Index))
		if isEnableOnlyRow(row) {
			t.Fatalf("a project row setting %s passed as enable-only", field.Name)
		}
	}
}

func setNonZero(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64, reflect.Int32:
		v.SetInt(1)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		setNonZero(t, s.Index(0))
		v.Set(s)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		setNonZero(t, p.Elem())
		v.Set(p)
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				setNonZero(t, v.Field(i))
				return
			}
		}
		t.Fatalf("struct %s has no exported field to set", v.Type())
	default:
		t.Fatalf("no non-zero value for kind %s", v.Kind())
	}
}
