package gojq

import (
	"encoding/json"
	"math"
	"math/big"
	"unsafe"
)

// WithMemory is a compiler option that accounts for the values a run holds.
// resize is called with the bytes the run needs in total, before they are
// allocated; its error ends the run as a [*MemoryError]. The input and the
// variables belong to the caller and are not counted.
func WithMemory(resize func(bytes int64) error) CompilerOption {
	return func(c *compiler) {
		c.resize = resize
	}
}

// MemoryError ends a run whose next value was refused by [WithMemory]. A query
// cannot catch it.
type MemoryError struct{ err error }

func (err *MemoryError) Error() string { return err.err.Error() }
func (err *MemoryError) Unwrap() error { return err.err }

const (
	slotBytes    = int64(unsafe.Sizeof([1]any{}))
	stringBytes  = int64(unsafe.Sizeof(""))
	objectBytes  = 128
	memberBytes  = 112
	sliceBytes   = int64(unsafe.Sizeof([]any{}))
	numberBytes  = 32
	matchBytes   = objectBytes + 4*memberBytes + 3*numberBytes
	memoryStep   = 64 << 10
	memoryRescan = 1 << 20
)

// memory accounts for one run. Bytes are added before they are allocated.
// What the run has dropped since is found by walking the values it still
// holds, each time the account has grown by as much as the last walk read.
type memory struct {
	env        *env
	resize     func(int64) error
	outside    []any
	used, held int64
	rescan     int64
	stacks     int64
}

func (m *memory) grow(n int64) error {
	if m == nil || n <= 0 {
		return nil
	}
	if m.used = add64(m.used, n); m.used <= m.held {
		return nil
	}
	if m.used > m.rescan {
		m.recount(n)
	}
	err := m.hold(add64(m.used, memoryStep) / memoryStep * memoryStep)
	if err != nil {
		m.recount(n)
		if err = m.hold(m.used); err != nil {
			return &MemoryError{err}
		}
	}
	return nil
}

func (m *memory) hold(bytes int64) error {
	if err := m.resize(bytes); err != nil {
		return err
	}
	m.held = bytes
	return nil
}

// recount replaces the account with what the run still holds and what it is
// about to add.
func (m *memory) recount(pending int64) {
	seen := &reachable{ends: map[uintptr]int64{}, objects: map[*OrderedObject]struct{}{}}
	for _, v := range m.outside {
		seen.walk(v)
	}
	outside := seen.bytes
	for _, b := range m.env.stack.data {
		seen.walk(b.value)
	}
	for _, b := range m.env.paths.data {
		seen.walk(b.value)
	}
	for _, v := range m.env.values {
		seen.walk(v)
	}
	m.stacks = m.env.stackBytes()
	m.used = add64(seen.bytes-outside+m.stacks, pending)
	m.rescan = add64(m.used, max(memoryRescan, seen.bytes))
}

// growBy accounts for a value that came from outside the run.
func (m *memory) growBy(v any) error {
	if m == nil {
		return nil
	}
	seen := &reachable{ends: map[uintptr]int64{}, objects: map[*OrderedObject]struct{}{}}
	seen.walk(v)
	return m.grow(seen.bytes)
}

// appendedBytes is what appending one more element allocates.
func appendedBytes(vs []any) int64 {
	if len(vs) < cap(vs) {
		return 0
	}
	return int64(2*len(vs)+4) * slotBytes
}

// growStacks accounts for the interpreter's own stacks, which recursion and
// backtracking lengthen.
func (m *memory) growStacks() error {
	if m == nil {
		return nil
	}
	bytes := m.env.stackBytes()
	if bytes <= m.stacks {
		return nil
	}
	n := bytes - m.stacks
	m.stacks = bytes
	return m.grow(n)
}

func (env *env) stackBytes() int64 {
	return int64(cap(env.stack.data)+cap(env.paths.data))*int64(unsafe.Sizeof(block{})) +
		int64(cap(env.scopes.data))*int64(unsafe.Sizeof(scopeBlock{})) +
		int64(cap(env.forks))*int64(unsafe.Sizeof(fork{})) +
		int64(cap(env.values))*slotBytes
}

// reachable adds up values, counting shared storage once. Slices and strings
// cut from one another share their end, so storage is known by where it ends.
type reachable struct {
	bytes   int64
	ends    map[uintptr]int64
	objects map[*OrderedObject]struct{}
}

func (r *reachable) storage(end uintptr, bytes int64) (known bool) {
	counted, known := r.ends[end]
	if bytes > counted {
		r.ends[end] = bytes
		r.bytes += bytes - counted
		return false
	}
	return known
}

func (r *reachable) text(s string) {
	if len(s) > 0 {
		r.storage(uintptr(unsafe.Pointer(unsafe.StringData(s)))+uintptr(len(s)), int64(len(s)))
	}
}

func (r *reachable) walk(v any) {
	switch v := v.(type) {
	case string:
		r.text(v)
	case json.Number:
		r.text(string(v))
	case []any:
		if cap(v) == 0 {
			return
		}
		bytes := int64(cap(v)) * slotBytes
		end := uintptr(unsafe.Pointer(unsafe.SliceData(v))) + uintptr(bytes)
		if r.storage(end, bytes) {
			return
		}
		for _, x := range v[:cap(v)] {
			r.walk(x)
		}
	case *OrderedObject:
		if v == nil {
			return
		}
		if _, ok := r.objects[v]; ok {
			return
		}
		r.objects[v] = struct{}{}
		r.bytes += objectSize(v.Len())
		for _, k := range v.keys {
			r.text(k)
			r.walk(v.values[k])
		}
	case pathValue:
		r.walk(v.path)
		r.walk(v.value)
	case []pathValue:
		for _, x := range v {
			r.bytes += int64(unsafe.Sizeof(x))
			r.walk(x)
		}
	case int, float64, *big.Int:
		r.bytes += numberBytes
	}
}

func add64(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func mul64(a, b int64) int64 {
	if a > 0 && b > math.MaxInt64/a {
		return math.MaxInt64
	}
	return a * b
}

func objectSize(n int) int64 { return objectBytes + int64(n)*memberBytes }
