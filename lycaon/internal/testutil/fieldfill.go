package testutil

// FillFields and FindText set and search every field of a value by reflection,
// so a test over a type covers fields added after it was written.

import (
	"reflect"
	"strconv"
	"strings"
	"time"
)

// FillInstant is the time FillFields writes.
var FillInstant = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

var fillTimeType = reflect.TypeFor[time.Time]()

// FillFields sets every exported field reachable from ptr: strings and byte strings
// to text, numbers to 7, booleans to true, times to FillInstant, pointers to a
// filled value, lists to one filled item, maps to one filled entry keyed by
// text, and empty interfaces to text. A type that contains itself is filled
// once along each path.
func FillFields(ptr any, text string) {
	fillField(reflect.ValueOf(ptr).Elem(), text, map[reflect.Type]bool{})
}

func fillField(v reflect.Value, text string, open map[reflect.Type]bool) {
	t := v.Type()
	if t == fillTimeType {
		v.Set(reflect.ValueOf(FillInstant))
		return
	}
	switch t.Kind() {
	case reflect.String:
		v.SetString(text)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7)
	case reflect.Interface:
		if t.NumMethod() == 0 {
			v.Set(reflect.ValueOf(text))
		}
	case reflect.Pointer:
		if open[t.Elem()] {
			return
		}
		p := reflect.New(t.Elem())
		fillField(p.Elem(), text, open)
		v.Set(p)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte(text))
			return
		}
		s := reflect.MakeSlice(t, 1, 1)
		fillField(s.Index(0), text, open)
		v.Set(s)
	case reflect.Array:
		for i := range v.Len() {
			fillField(v.Index(i), text, open)
		}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return
		}
		m := reflect.MakeMapWithSize(t, 1)
		key := reflect.New(t.Key()).Elem()
		key.SetString(text)
		value := reflect.New(t.Elem()).Elem()
		fillField(value, text, open)
		m.SetMapIndex(key, value)
		v.Set(m)
	case reflect.Struct:
		open[t] = true
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				fillField(v.Field(i), text, open)
			}
		}
		delete(open, t)
	default:
		panic("testutil.FillFields cannot fill a " + t.Kind().String() + " field of " + t.String())
	}
}

// FindText returns the Go path of every string and map key under v that
// contains needle, through exported fields only. Byte strings are binary, not
// text.
func FindText(v any, needle string) []string {
	var found []string
	var walk func(reflect.Value, string)
	walk = func(v reflect.Value, path string) {
		switch v.Kind() {
		case reflect.String:
			if strings.Contains(v.String(), needle) {
				found = append(found, path)
			}
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem(), path)
			}
		case reflect.Struct:
			for i := range v.NumField() {
				if field := v.Type().Field(i); field.IsExported() {
					walk(v.Field(i), path+"."+field.Name)
				}
			}
		case reflect.Slice, reflect.Array:
			if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
				return
			}
			for i := range v.Len() {
				walk(v.Index(i), path+"["+strconv.Itoa(i)+"]")
			}
		case reflect.Map:
			iter := v.MapRange()
			for iter.Next() {
				key := iter.Key()
				if key.Kind() == reflect.String && strings.Contains(key.String(), needle) {
					found = append(found, path+"{key}")
				}
				walk(iter.Value(), path+"["+key.String()+"]")
			}
		default:
			// Numbers, booleans, channels and functions hold no text.
		}
	}
	walk(reflect.ValueOf(&v).Elem(), "")
	return found
}
