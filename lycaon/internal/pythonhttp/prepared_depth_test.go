package pythonhttp

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestPreparedJSONDepthAtBodyLimit(t *testing.T) {
	const nesting = 10001
	ref := secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001")
	for _, input := range []string{"ordinary", ref} {
		doc := strings.Repeat("[", nesting) + `"` + input + `"` + strings.Repeat("]", nesting)
		body := append([]byte(doc), bytes.Repeat([]byte(" "), (32<<20)-len(doc))...)
		p := preparedHTTP{args: map[string]any{}}
		err := p.setBody("application/json", body)
		if input == ref && err == nil || input != ref && (err != nil || !bytes.Equal(body, p.body)) {
			t.Fatal("over-depth JSON did not follow the opaque-body rule")
		}
	}
}
