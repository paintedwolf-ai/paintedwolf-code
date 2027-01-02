package parser_test

import (
	"reflect"
	"testing"

	"github.com/benhoyt/goawk/parser"
)

func TestConstructsListsRefusableFeaturesInSourceOrder(t *testing.T) {
	src := `BEGIN { system("x") }
/re+/ { print > "f"; printf "%s" | "sort"; "cmd" | getline; getline v < "file" }
function g() { print >> "f" }`
	program, err := parser.ParseProgram([]byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range program.Constructs() {
		kinds = append(kinds, c.Kind+":"+c.Regex)
		if c.Line < 1 || c.Column < 1 {
			t.Fatalf("construct without a position: %+v", c)
		}
	}
	want := []string{"system:", "regex:re+", "output-file:", "output-pipe:", "input-pipe:", "getline-file:", "output-file:"}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatalf("constructs %q, want %q", kinds, want)
	}
	plain, _ := parser.ParseProgram([]byte(`{ print $1 } END { getline; print }`), nil)
	if got := plain.Constructs(); len(got) != 0 {
		t.Fatalf("plain program constructs %+v", got)
	}
}

func TestConstructsReportsPatternPositionsAndSourceOrder(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []parser.Construct
	}{
		{
			name: "pattern alone",
			src:  "  /a+?/",
			want: []parser.Construct{
				{Kind: "regex", Regex: "a+?", Line: 1, Column: 3},
			},
		},
		{
			name: "range pattern alone",
			src:  "/a+?/, /b+?/",
			want: []parser.Construct{
				{Kind: "regex", Regex: "a+?", Line: 1, Column: 1},
				{Kind: "regex", Regex: "b+?", Line: 1, Column: 8},
			},
		},
		{
			name: "pattern after BEGIN",
			src:  "BEGIN { x = 1 }\n  /a+?/",
			want: []parser.Construct{
				{Kind: "regex", Regex: "a+?", Line: 2, Column: 3},
			},
		},
		{
			name: "function before BEGIN",
			src:  "function g() { print >> \"f\" }\nBEGIN { system(\"x\") }",
			want: []parser.Construct{
				{Kind: "output-file", Line: 1, Column: 16},
				{Kind: "system", Line: 2, Column: 9},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			program, err := parser.ParseProgram([]byte(tc.src), nil)
			if err != nil {
				t.Fatal(err)
			}
			got := program.Constructs()
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Constructs() =\n%#v\nwant:\n%#v", got, tc.want)
			}
		})
	}
}
