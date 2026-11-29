package secretcap

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestEncodedProjectionHistories(t *testing.T) {
	const id = "9451ac87-2ef0-4647-b55d-92fda6921ec9"
	fields := []string{"content", "headers", "body", "query", "arguments", "argv", "result"}
	shapes := []string{"space here", "path/part", "δ雪", "quote\"line\n", "x+y&z"}
	for _, seed := range []int64{11, 29} {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			for i := range 500 {
				value := fmt.Sprintf("public-fixture-%016x-%s", random.Uint64(), shapes[random.Intn(len(shapes))])
				resolution := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
				forms := append([]string{value}, secretmatch.EncodedForms(value)...)
				field := fields[i%len(fields)]
				form := random.Intn(len(forms))
				carrier := func(text string) map[string]any {
					return map[string]any{field: []any{"before | " + text + " | after"}, "public": "unchanged"}
				}
				got := resolution.ReferenceEchoesIn(carrier(forms[form]))
				if !reflect.DeepEqual(got, carrier(secretmatch.ReferenceToken(id))) {
					t.Fatalf("case %d: projection differs for field %s, form %d", i, field, form)
				}
			}
		})
	}
}
