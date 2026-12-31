package vocabsets

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func TestExtractTSStringUnicodeEscapes(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "single_quoted_unicode_escape",
			src:  `const copied = ['\u0066oo', 'bar'];`,
			want: []string{"bar", "foo"},
		},
		{
			name: "double_quoted_braced_unicode_escape",
			src:  `const copied = ["\u{66}oo", "bar"];`,
			want: []string{"bar", "foo"},
		},
		{
			name: "template_literal_unicode_escape",
			src:  "const copied = [`\\u0066oo`, `bar`];",
			want: []string{"bar", "foo"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte(tc.src)
			tree, lang, err := invariants.ParseTreeSitter("typescript", src)
			if err != nil {
				t.Fatalf("parse typescript: %v", err)
			}
			defer tree.Release()
			var got []LiteralSet
			walkTSNode(tree.RootNode(), lang, src, "lycaon-den/src/example.ts", tsImports{}, &got)
			if len(got) != 1 || !slices.Equal(got[0].Members, tc.want) {
				t.Fatalf("extracted sets = %+v, want single set with members %v", got, tc.want)
			}
		})
	}
}
