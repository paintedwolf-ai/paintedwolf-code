package yqlib

import (
	"container/list"
	"strings"
	"testing"
)

// What an operator yields is in the account of its evaluation, down to the
// last child: the next operator multiplies only what is accounted for.
func TestEveryResultIsInTheAccountOfItsEvaluation(t *testing.T) {
	const input = `{a: [1, 2, 3], b: {c: x, d: "a,b"}, e: [{k: 1, v: x}, {k: 2, v: y}], n: null}`
	for _, expression := range []string{
		`.`, `..`, `.a[]`, `.a[5]`, `.z.y`, `.a[7] = 1`, `.b.q = {"r": [1]}`, `del(.a[0])`,
		`[1, "x", null, true]`, `{"k": .a[]}`, `[.a[] | . * 2]`, `.a + .a`, `.b * {"c": {"z": 1}}`, `.a - [1]`, `"x" * 3`, `"a,b" / ","`,
		`.b | keys`, `.a | keys`, `.b | to_entries`, `.a | to_entries`, `.b | with_entries(.value += "z")`, `.b | to_entries | from_entries`,
		`.a | map(. + 1)`, `.b | map_values("n")`, `.a | reverse`, `.a | sort`, `.e | sort_by(.k)`, `.e | group_by(.k)`, `.e | unique_by(.v)`,
		`.a | unique`, `[[1, [2]], 3] | flatten`, `[[1], [2, 3], []] | pivot`, `[{"a": 1}, {"b": 2}] | pivot`, `.b | pick(["c"])`, `.b | omit(["c"])`,
		`.b.d | split(",")`, `.a | join("-")`, `.b.d | sub("a", "z")`, `.b.d | match("(a),(b)")`, `.b.d | [match("."; "g")]`, `.b.d | capture("(?P<l>a)")`, `.b.d | test("a")`,
		`"\(.b.c) \(.a)"`, `.b | to_yaml`, `.b | to_json(2)`, `"{x: [1, 2]}" | from_yaml`, `"x: 1" | from_yaml | .x`, `.a[0] | parent`, `.a[0] | parents`, `.a[0] | path`, `.b.c | key`,
		`.a as $x | $x`, `.a[] as $i ireduce (0; . + $i)`, `.a | length`, `.a | has(1)`, `.a | any`, `.a | contains([1])`, `.a[0] == 1`, `.a[0] < 2`, `.n // "d"`, `.a | first`, `.a | shuffle`,
		`select(.a)`, `.. | select(tag == "!!str")`, `.b | tag`, `.b | kind`, `.b style = "flow"`, `now`, `explode(.)`, `with(.b; .c = 1)`, `eval(".a")`, `empty`,
	} {
		t.Run(expression, func(t *testing.T) {
			decoder := NewYamlDecoder(ConfiguredYamlPreferences)
			if err := decoder.Init(strings.NewReader(input)); err != nil {
				t.Fatal("open the document:", err)
			}
			document, err := decoder.Decode()
			if err != nil {
				t.Fatal("read the document:", err)
			}
			memory := &Memory{Reserve: func(*CandidateNode, int) {}}
			memory.Own(document)
			matches := list.New()
			matches.PushBack(document)
			results, err := memory.NewAllAtOnceEvaluator().EvaluateCandidateNodes(expression, matches)
			if err != nil {
				t.Fatal("evaluate:", err)
			}
			for el := results.Front(); el != nil; el = el.Next() {
				requireAccount(t, el.Value.(*CandidateNode), memory)
			}
		})
	}
}

func requireAccount(t *testing.T, node *CandidateNode, memory *Memory) {
	t.Helper()
	if node.memory != memory {
		t.Errorf("%s %q at %s is outside the account", node.Tag, node.Value, node.GetNicePath())
	}
	for _, child := range node.Content {
		requireAccount(t, child, memory)
	}
}
