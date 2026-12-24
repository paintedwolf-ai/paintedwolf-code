package gojq

import (
	"errors"
	"runtime"
	"strings"
	"testing"
)

var errNoMemory = errors.New("no memory")

// evaluate runs query with room for limit bytes and returns its first result,
// the most it asked for and what it allocated.
func evaluate(t *testing.T, query string, input any, limit int64) (result any, asked, allocated int64) {
	t.Helper()
	parsed, err := Parse(query)
	if err != nil {
		t.Fatalf("parse %s: %v", query, err)
	}
	code, err := Compile(parsed, WithMemory(func(bytes int64) error {
		if bytes > limit {
			return errNoMemory
		}
		asked = max(asked, bytes)
		return nil
	}))
	if err != nil {
		t.Fatalf("compile %s: %v", query, err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	result, _ = code.Run(input).Next()
	runtime.ReadMemStats(&after)
	return result, asked, int64(after.TotalAlloc - before.TotalAlloc)
}

// Every built-in function, given large values of each kind, allocates no more
// than a small multiple of what it accounted for.
func TestEveryFunctionAccountsForWhatItBuilds(t *testing.T) {
	const length = 1 << 17
	text := strings.Repeat("a1,", length/3)
	numbers, texts, rows := make([]any, length), make([]any, length), make([]any, 256)
	object := NewObject(length / 8)
	for i := range numbers {
		numbers[i], texts[i] = i%251, "ab"
	}
	for i := range rows {
		rows[i] = numbers[:length/256]
	}
	for i := range length / 8 {
		object.Set(strings.Repeat("k", 1+i%5)+string(rune('0'+i%10))+text[i:i+4]+string(rune(0x4e00+i)), i)
	}
	inputs := []any{text, strings.Repeat("[1],", length/4), numbers, texts, rows, object, 1e9}
	arguments := []any{text, ",", "", "g", numbers, []any{length * 8}, []any{[]any{0}, []any{"a"}}, 1e9, object, nil}
	for name, fn := range internalFuncs {
		if fn.callback == nil {
			continue
		}
		for _, input := range inputs {
			for arity := range 4 {
				if !fn.accept(arity) {
					continue
				}
				for _, argument := range arguments {
					args := []any{input, argument, argument}[:arity]
					if arity == 1 {
						args[0] = argument
					}
					assertAccounted(t, name, fn, input, args)
					if arity == 0 {
						break
					}
				}
			}
		}
	}
}

func assertAccounted(t *testing.T, name string, fn function, input any, args []any) {
	t.Helper()
	const limit, factor, fixed = 64 << 20, 3, 256 << 10
	var asked int64
	m := &memory{env: newEnv(t.Context()), resize: func(bytes int64) error {
		if bytes > limit {
			return errNoMemory
		}
		asked = max(asked, bytes)
		return nil
	}}
	if err := m.growFor(name, input, args); err != nil {
		return
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn.callback(input, args)
	runtime.ReadMemStats(&after)
	if allocated := int64(after.TotalAlloc - before.TotalAlloc); allocated > factor*asked+fixed {
		t.Errorf("%s(%T; %d arguments) allocated %d bytes and accounted for %d", name, input, len(args), allocated, asked)
	}
}

// A query is refused before it holds more than its room, however it gets
// there, and it cannot catch the refusal.
func TestQueriesEndBeforeTheyHoldMoreThanTheirRoom(t *testing.T) {
	const limit = 8 << 20
	for _, query := range []string{
		`"x" * 2000000000`,
		`.[500000000] = 1`,
		`[range(1000000000)]`,
		`reduce range(1000000000) as $i ([]; . + [$i])`,
		`reduce range(60) as $i ("x"; . + .)`,
		`reduce range(60) as $i ([1]; . + .)`,
		`reduce range(60) as $i ([1]; [., .]) | tojson`,
		`reduce range(60) as $i ([1]; [., .]) | flatten`,
		`reduce range(60) as $i ([1]; [., .]) | delpaths([[0]])`,
		`def deeper: 1 + deeper; deeper`,
		`[limit(1000000000; repeat("a long enough text" + "x"))]`,
		`[range(100000)] | [., .] | transpose | [., ., ., .] | transpose | tojson * 1000`,
		`("a" * 1000000) | [match("a"; "g")]`,
		`("a" * 1000000) | explode | map([.])`,
	} {
		for _, form := range []string{query, "try (" + query + ") catch 1", "(" + query + ")? // 1"} {
			result, _, allocated := evaluate(t, form, nil, limit)
			err, ok := result.(error)
			var refused *MemoryError
			if !ok || !errors.As(err, &refused) || !errors.Is(err, errNoMemory) {
				t.Errorf("%s: got %.80v, want a refusal", form, result)
			}
			if allocated > 64*limit {
				t.Errorf("%s: allocated %d bytes with room for %d", form, allocated, limit)
			}
		}
	}
}

// What a query has dropped is free again: work far above the room succeeds as
// long as little of it is held at once.
func TestDroppedValuesFreeTheirRoom(t *testing.T) {
	const limit = 8 << 20
	for query, want := range map[string]any{
		`reduce range(2000) as $i (0; . + ("x" * 100000 | length))`:                    200000000,
		`[range(100000)] | reduce range(100) as $i (.; map(. + 1)) | length`:           100000,
		`reduce range(100000) as $i ({}; .[($i % 10 | tostring)] += [$i][0]) | length`: 10,
		`last(range(3000000))`: 2999999,
	} {
		result, _, _ := evaluate(t, query, nil, limit)
		if result != want {
			t.Errorf("%s = %.80v, want %v", query, result, want)
		}
	}
}
