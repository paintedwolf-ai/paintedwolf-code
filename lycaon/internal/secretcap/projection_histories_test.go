package secretcap

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestEncodedProjectionHistories(t *testing.T) {
	const id = "9451ac87-2ef0-4647-b55d-92fda6921ec9"
	shapes := []string{"space here", "path/part", "δ雪", "quote\"line\n", "x+y&z"}
	for _, seed := range []int64{11, 29} {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			for i := range 500 {
				value := fmt.Sprintf("public-fixture-%016x-%s", random.Uint64(), shapes[random.Intn(len(shapes))])
				resolution := &Resolution{values: map[string]resolvedValue{id: {id: id, value: value}}}
				forms := append([]string{value}, secretmatch.EncodedForms(value)...)
				form := random.Intn(len(forms))
				got := resolution.ReferenceEchoes("before | " + forms[form] + " | after")
				if want := "before | " + secretmatch.ReferenceToken(id) + " | after"; got != want {
					t.Fatalf("case %d: projection differs for form %d: %q", i, form, got)
				}
			}
		})
	}
}
