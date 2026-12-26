package gojq

import (
	"encoding/json"
	"math"
	"math/big"
	"strings"
)

// resultSizes gives, for each built-in function that builds a value, the most
// bytes it can allocate for these arguments. Counting stops once the answer
// passes room. A function without an entry returns one of its arguments, a
// part of one, or a value of fixed size.
var resultSizes = map[string]func(v any, args []any, room int64) int64{
	"keys":           sizeOfKeys,
	"keys_unsorted":  sizeOfKeys,
	"add":            func(v any, _ []any, room int64) int64 { return sizeOfSum(v, 0, room) },
	"join":           func(v any, args []any, room int64) int64 { return sizeOfSum(v, textLength(args[0]), room) },
	"tostring":       sizeOfText(1),
	"tojson":         sizeOfText(1),
	"error":          sizeOfText(1),
	"format":         sizeOfText(6),
	"_tohtml":        sizeOfText(5),
	"_touri":         sizeOfText(3),
	"_tourid":        sizeOfText(1),
	"_tocsv":         sizeOfText(2),
	"_totsv":         sizeOfText(2),
	"_tosh":          sizeOfText(4),
	"_tobase64":      sizeOfText(2),
	"_tobase64d":     sizeOfText(1),
	"tonumber":       sizeOfString(1),
	"ascii_downcase": sizeOfString(1),
	"ascii_upcase":   sizeOfString(1),
	"explode":        sizeOfString(slotBytes + numberBytes),
	"implode":        func(v any, _ []any, _ int64) int64 { return 4 * length(v) },
	"fromjson":       func(v any, _ []any, _ int64) int64 { return sizeOfParsed(v) },
	"reverse":        func(v any, _ []any, _ int64) int64 { return max(5*textLength(v), slots(v)) },
	"indices":        sizeOfSearch,
	"index":          sizeOfSearch,
	"rindex":         sizeOfSearch,
	"split":          func(v any, args []any, _ int64) int64 { return sizeOfSplit(v, args[0]) },
	"_add":           func(_ any, args []any, _ int64) int64 { return copied(args[0]) + copied(args[1]) },
	"_subtract":      func(_ any, args []any, _ int64) int64 { return copied(args[0]) },
	"_multiply":      sizeOfProduct,
	"_divide":        func(_ any, args []any, _ int64) int64 { return sizeOfSplit(args[0], args[1]) },
	"flatten":        sizeOfFlattened,
	"min":            sizeOfSorted,
	"max":            sizeOfSorted,
	"_min_by":        sizeOfSorted,
	"_max_by":        sizeOfSorted,
	"sort":           sizeOfSorted,
	"_sort_by":       sizeOfSorted,
	"_group_by":      sizeOfSorted,
	"unique":         sizeOfSorted,
	"_unique_by":     sizeOfSorted,
	"transpose":      func(v any, _ []any, _ int64) int64 { return sizeOfTransposed(v) },
	"setpath": func(v any, args []any, _ int64) int64 {
		return sizeOfUpdate(v, args[0], nil)
	},
	"_setpath": func(v any, args []any, _ int64) int64 {
		return sizeOfUpdate(v, args[0], args[2].(allocator))
	},
	"delpaths":      sizeOfDeletion,
	"_delpaths":     sizeOfDeletion,
	"_captures":     func(v any, _ []any, _ int64) int64 { return objectSize(int(length(v))) },
	"strftime":      func(_ any, args []any, _ int64) int64 { return sizeOfTime(args[0]) },
	"strflocaltime": func(_ any, args []any, _ int64) int64 { return sizeOfTime(args[0]) },
}

// growFor accounts for the value a built-in function is about to build. What a
// host function builds depends on the host; its arguments may be printed.
func (m *memory) growFor(name string, v any, args []any) error {
	if m == nil {
		return nil
	}
	size, ok := resultSizes[name]
	if !ok {
		if _, builtin := internalFuncs[name]; builtin || strings.HasPrefix(name, "_") {
			return nil
		}
		size = sizeOfText(1)
	}
	room := m.held + roomToCount
	n := size(v, args, room)
	if n > room {
		n = math.MaxInt64
	}
	return m.grow(n)
}

// roomToCount is the most that one step may add; a larger size is not counted
// to its end and is always refused.
const roomToCount = 256 << 20

func textLength(v any) int64 {
	switch v := v.(type) {
	case string:
		return int64(len(v))
	case json.Number:
		return int64(len(v))
	case *big.Int:
		return int64(v.BitLen()/3 + 2)
	case bool, int, float64:
		return numberBytes
	default:
		return 0
	}
}

func length(v any) int64 {
	switch v := v.(type) {
	case []any:
		return int64(len(v))
	case *OrderedObject:
		return int64(v.Len())
	default:
		return 0
	}
}

func slots(v any) int64 { return length(v) * slotBytes }

// copied is the size of a copy that shares its elements.
func copied(v any) int64 {
	switch v := v.(type) {
	case string:
		return int64(len(v))
	case []any:
		return slots(v)
	case *OrderedObject:
		return objectSize(v.Len())
	default:
		return 0
	}
}

func sizeOfKeys(v any, _ []any, _ int64) int64 {
	return length(v) * (slotBytes + 2*stringBytes)
}

func sizeOfText(factor int64) func(any, []any, int64) int64 {
	return func(v any, args []any, room int64) int64 {
		size := encodedLength(v, room)
		for _, x := range args {
			size = add64(size, encodedLength(x, room))
		}
		return mul64(factor+1, size)
	}
}

func encodedLength(v any, room int64) int64 {
	if s, ok := v.(string); ok {
		return int64(len(s))
	}
	return EncodedSize(v, MarshalOptions{}, room)
}

func sizeOfString(factor int64) func(any, []any, int64) int64 {
	return func(v any, _ []any, _ int64) int64 { return mul64(factor, textLength(v)) }
}

// sizeOfSum allows for a builder that doubles as it grows.
func sizeOfSum(v any, separator, room int64) int64 {
	vs, ok := values(v)
	if !ok {
		return 0
	}
	size := slots(v)
	for _, x := range vs {
		size = add64(size, add64(separator, max(textLength(x), copied(x))))
		if size > room {
			break
		}
	}
	return mul64(2, size)
}

func sizeOfSearch(v any, args []any, _ int64) int64 {
	return add64(slots(v), (slotBytes+numberBytes)*(textLength(v)+textLength(args[0])))
}

func sizeOfSplit(v, separator any) int64 {
	s, ok := v.(string)
	if !ok {
		return 0
	}
	sep, ok := separator.(string)
	if !ok {
		return 0
	}
	return int64(strings.Count(s, sep)+1) * (slotBytes + 2*stringBytes)
}

func sizeOfProduct(_ any, args []any, room int64) int64 {
	l, r := args[0], args[1]
	if l, ok := l.(*OrderedObject); ok {
		if r, ok := r.(*OrderedObject); ok {
			return sizeOfMerge(l, r, room)
		}
	}
	if _, ok := l.(string); !ok {
		l, r = r, l
	}
	s, ok := l.(string)
	if !ok {
		return 0
	}
	n, ok := toFloat(r)
	if !ok || !(n > 0) {
		return 0
	}
	return mul64(int64(len(s)), int64(min(n, 1<<31)))
}

func sizeOfMerge(l, r *OrderedObject, room int64) int64 {
	size := objectSize(l.Len() + r.Len())
	r.Range(func(k string, v any) bool {
		if v, ok := v.(*OrderedObject); ok {
			if w, ok := l.values[k].(*OrderedObject); ok {
				size = add64(size, sizeOfMerge(w, v, room-size))
			}
		}
		return size <= room
	})
	return size
}

func sizeOfFlattened(v any, args []any, room int64) int64 {
	vs, _ := values(v)
	depth := float64(-1)
	if len(args) > 0 {
		depth, _ = toFloat(args[0])
	}
	return slots(v) + 2*slotBytes*countFlattened(vs, depth, room/slotBytes)
}

func countFlattened(vs []any, depth float64, room int64) int64 {
	var n int64
	for _, v := range vs {
		if vs, ok := v.([]any); ok && depth != 0 {
			n += 1 + countFlattened(vs, depth-1, room-n)
		} else {
			n++
		}
		if n > room {
			break
		}
	}
	return n
}

func sizeOfSorted(v any, _ []any, _ int64) int64 { return 8 * slots(v) }

func sizeOfTransposed(v any) int64 {
	var longest int64
	rows, _ := v.([]any)
	for _, row := range rows {
		longest = max(longest, length(row))
	}
	return mul64(longest, slots(v)+4*slotBytes)
}

// sizeOfUpdate follows update: each container on the path is copied, unless
// the allocator already owns it, and an index past the end lengthens an array.
func sizeOfUpdate(v, p any, a allocator) int64 {
	path, _ := p.([]any)
	var size int64
	for _, k := range path {
		switch k := k.(type) {
		case string:
			o, _ := v.(*OrderedObject)
			if o == nil || !a.allocated(o) {
				size = add64(size, objectSize(o.Len()+1))
			} else {
				size = add64(size, memberBytes)
			}
			v, _ = o.Get(k)
		case *OrderedObject:
			vs, _ := v.([]any)
			start, _ := k.Get("start")
			end, _ := k.Get("end")
			size = add64(size, 2*slots(v))
			if v = slice(vs, end, start); v == nil {
				return size
			}
		default:
			i, ok := toInt(k)
			if !ok {
				return size
			}
			vs, _ := v.([]any)
			if i < 0 {
				i += len(vs)
			}
			if vs == nil || !a.allocated(vs) || i >= cap(vs) {
				size = add64(size, mul64(slotBytes, max(int64(i)+1, 2*int64(cap(vs)))))
			}
			v = index(vs, i)
		}
	}
	return size
}

func sizeOfDeletion(v any, args []any, room int64) int64 {
	paths, _ := args[0].([]any)
	if len(paths) == 0 {
		return 0
	}
	return 2 * containers(v, room)
}

func containers(v any, room int64) int64 {
	size := copied(v)
	switch v := v.(type) {
	case string:
		return 0
	case []any:
		for _, x := range v {
			if size > room {
				break
			}
			size = add64(size, containers(x, room-size))
		}
	case *OrderedObject:
		v.Range(func(_ string, x any) bool {
			size = add64(size, containers(x, room-size))
			return size <= room
		})
	}
	return size
}

func sizeOfTime(format any) int64 {
	s, ok := format.(string)
	if !ok {
		return 0
	}
	const widest = 1024
	return 2 * (int64(len(s)) + widest*int64(strings.Count(s, "%")))
}

// sizeOfParsed counts what each delimiter of a JSON text can introduce.
func sizeOfParsed(v any) int64 {
	s, ok := v.(string)
	if !ok {
		return 0
	}
	size := 2 * int64(len(s))
	for i := range len(s) {
		switch s[i] {
		case '{':
			size += 3 * objectBytes
		case ':':
			size += 2 * memberBytes
		case '[':
			size += 4 * slotBytes
		case ',':
			size += 2*slotBytes + numberBytes
		}
	}
	return size
}
