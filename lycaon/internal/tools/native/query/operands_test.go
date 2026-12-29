package query

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Review names the files jq and yq open and nothing else: not the filter, an
// evaluation word, a positional value or a stream the evaluator holds.
func TestQueryOperandsAreDeclaredTargets(t *testing.T) {
	h := newHarness(t, map[string]string{"in.yaml": "a: 1\n"})
	stream := commandprogram.NewProcessSubstitution("/dev/fd/63", "<(", nil, nil)
	held := commandprogram.NewFieldWithParts("/dev/fd/63", commandprogram.Field{}.Span, []commandprogram.FieldPart{{Value: "/dev/fd/63", Substitution: stream}})
	words := func(values ...string) commandprogram.Fields {
		out := make(commandprogram.Fields, len(values))
		for i, value := range values {
			out[i].Value = value
		}
		return out
	}
	for name, c := range map[string]struct {
		argv commandprogram.Fields
		want []commandprogram.PathTarget
	}{
		"jq filter":              {words("jq", ".a", "in.json"), []commandprogram.PathTarget{{Path: "in.json"}}},
		"jq filter file":         {words("jq", "-f", "filter.jq", "in.json"), []commandprogram.PathTarget{{Path: "filter.jq"}, {Path: "in.json"}}},
		"jq positional":          {words("jq", ".a", "in.json", "--args", "one"), []commandprogram.PathTarget{{Path: "in.json"}}},
		"yq expression":          {words("yq", ".a", "in.yaml"), []commandprogram.PathTarget{{Path: "in.yaml"}}},
		"yq evaluation word":     {words("yq", "eval-all", ".a", "in.yaml"), []commandprogram.PathTarget{{Path: "in.yaml"}}},
		"yq in place":            {words("yq", "-i", ".a = 2", "in.yaml"), []commandprogram.PathTarget{{Path: "in.yaml", Write: true}}},
		"yq stream before files": {append(append(words("yq"), held), words("in.yaml")...), []commandprogram.PathTarget{{Path: "in.yaml"}}},
		"yq stream alone":        {append(words("yq"), held), nil},
	} {
		bound, err := (commandprogram.CatalogBinder{}).Bind(h.owners.specs[c.argv[0].Value], c.argv)
		if err != nil {
			t.Fatalf("%s: bind: %v", name, err)
		}
		operands, err := readOperands(t.Context(), bound, h.program.Paths)
		testutil.FailErr(t, "read operands", err)
		if got := queryPathTargets(bound, operands); !slices.Equal(got, c.want) {
			t.Errorf("%s: targets %+v, want %+v", name, got, c.want)
		}
	}
}
