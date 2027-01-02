package hostfact

import (
	"reflect"
	"slices"
	"strings"
)

// Canonical session role identities shared by OAR and prompt Reader bindings.
const (
	RoleCoordinator = "coordinator"
	RoleWorker      = "worker"
)

// AllRoles returns the closed list of session roles in canonical order.
func AllRoles() []string {
	return []string{RoleCoordinator, RoleWorker}
}

// ValidRole reports whether role is a declared session role.
func ValidRole(role string) bool {
	return slices.Contains(AllRoles(), strings.TrimSpace(role))
}

// CloneValue copies a value with every map and slice nested in it, whatever
// their types; nil and empty ones stay what they are. What a pointer or an
// unexported field leads to stays shared.
func CloneValue(value any) any {
	if value == nil {
		return nil
	}
	return cloneNested(reflect.ValueOf(value)).Interface()
}

func cloneNested(value reflect.Value) reflect.Value {
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return value
		}
		out := reflect.New(value.Type()).Elem()
		out.Set(cloneNested(value.Elem()))
		return out
	case reflect.Slice:
		if value.IsNil() {
			return value
		}
		out := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		for i := range value.Len() {
			out.Index(i).Set(cloneNested(value.Index(i)))
		}
		return out
	case reflect.Map:
		if value.IsNil() {
			return value
		}
		out := reflect.MakeMapWithSize(value.Type(), value.Len())
		for entries := value.MapRange(); entries.Next(); {
			out.SetMapIndex(entries.Key(), cloneNested(entries.Value()))
		}
		return out
	case reflect.Array:
		out := reflect.New(value.Type()).Elem()
		for i := range value.Len() {
			out.Index(i).Set(cloneNested(value.Index(i)))
		}
		return out
	case reflect.Struct:
		out := reflect.New(value.Type()).Elem()
		out.Set(value)
		for i := range out.NumField() {
			if field := out.Field(i); field.CanSet() {
				field.Set(cloneNested(value.Field(i)))
			}
		}
		return out
	default:
		return value
	}
}

// RolesCoverAll reports whether covered includes every declared session role.
func RolesCoverAll(covered map[string]bool) bool {
	return slices.IndexFunc(AllRoles(), func(r string) bool { return !covered[r] }) == -1
}
