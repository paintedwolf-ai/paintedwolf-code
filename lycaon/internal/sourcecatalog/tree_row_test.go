package sourcecatalog

import (
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

type valuesScanner []any

func (v valuesScanner) Scan(dest ...any) error {
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(v[i]))
	}
	return nil
}

// Change detection compares exactly what the store keeps: for every node
// field, enumerated by reflection, a change is detected precisely when it
// survives a write and read back.
func TestTreeNodeChangeDetectionMatchesStoredRow(t *testing.T) {
	base := TreeNode{Entry: Entry{Path: "a", Modified: time.Unix(1, 0).UTC()}}
	roundTrip := func(n TreeNode) TreeNode {
		out, err := scanTreeNode(valuesScanner(treeValues(n)))
		testutil.FailErr(t, "scanTreeNode failed", err)
		return out
	}
	for _, field := range reflect.VisibleFields(reflect.TypeOf(base)) {
		if field.Anonymous {
			continue
		}
		changed := base
		v := reflect.ValueOf(&changed).Elem().FieldByIndex(field.Index)
		switch v.Kind() {
		case reflect.String:
			v.SetString("b")
		case reflect.Bool:
			v.SetBool(!v.Bool())
		case reflect.Int, reflect.Int64:
			v.SetInt(v.Int() + 1)
		case reflect.Uint32:
			v.SetUint(v.Uint() + 1)
		case reflect.Struct:
			switch v.Interface().(type) {
			case time.Time:
				v.Set(reflect.ValueOf(time.Unix(2, 0).UTC()))
			case fspath.FileObservation:
				v.Set(reflect.ValueOf(fspath.FileObservation{Size: 1, Known: true}))
			default:
				t.Fatalf("field %s has unhandled type %s", field.Name, v.Type())
			}
		default:
			t.Fatalf("field %s has unhandled kind %s", field.Name, v.Kind())
		}
		stored := !reflect.DeepEqual(roundTrip(base), roundTrip(changed))
		if sameTreeNode(base, changed) == stored {
			t.Fatalf("field %s: stored change %v, detected change %v", field.Name, stored, !sameTreeNode(base, changed))
		}
	}
}
