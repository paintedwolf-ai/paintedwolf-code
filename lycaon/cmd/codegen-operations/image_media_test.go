package main

import (
	"fmt"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestImageMediaRequiresAnExplicitClosedBinarySuccessResponse(t *testing.T) {
	t.Parallel()
	const response = `paths:
  /image:
    get:
      operationId: getImage
      x-image-response: %t
      responses:
        "200":
          content: %s
        "404":
          content: {image/error: {schema: {type: string, format: binary}}}
`
	const valid = `{image/z: {schema: {type: string, format: binary}}, image/a: {schema: {type: string, format: binary}}}`
	for _, tc := range []struct {
		name    string
		optIn   bool
		content string
		want    []string
		reject  bool
	}{
		{"closed", true, valid, []string{"image/a", "image/z"}, false},
		{"ordinary download", false, valid, nil, false},
		{"missing", true, "{}", nil, true},
		{"wildcard", true, `{"image/*": {schema: {type: string, format: binary}}}`, nil, true},
		{"parameters", true, `{"image/a;v=1": {schema: {type: string, format: binary}}}`, nil, true},
		{"unrelated bytes", true, `{application/octet-stream: {schema: {type: string, format: binary}}}`, nil, true},
		{"nonbinary", true, `{image/a: {schema: {type: string}}}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spec document
			testutil.FailErr(t, "read schema", yaml.Unmarshal([]byte(fmt.Sprintf(response, tc.optIn, tc.content)), &spec))
			ops, err := loadOperations(spec)
			if tc.reject {
				if err == nil {
					t.Fatalf("accepted invalid image declaration %s", tc.content)
				}
				return
			}
			testutil.FailErr(t, "load operations", err)
			if len(ops) != 1 || !slices.Equal(ops[0].ImageMediaTypes, tc.want) {
				t.Fatalf("operations = %+v, want media %v", ops, tc.want)
			}
		})
	}
}
