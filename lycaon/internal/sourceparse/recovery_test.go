package sourceparse

import (
	"testing"
)

func TestYAMLScalarEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		status     int
	}{
		{"mapping", "a: [x]\n", 0},
		{"comment", "a: x # unclosed [\n", 0},
		{"directive", "%YAML 1.2\n---\na: value\n", 0},
		{"multiline", "key: one\n  two\n", 0},
		{"anchored", "data: &name [a,b]\nitem: *name\n", 0},
		{"quoted", "key: \"open [ bar\"\n", 0},
		{"lost list", "a: [x\n", 3},
		{"lost quote", "a: \"missing\n", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := managed(t, workspace{"a.yaml": tc.text})
			for range 2 {
				if got := c.query(t, "SELECT count(*)>0 FROM nodes;", tc.status); got != "1\n" {
					t.Fatalf("lost syntax %q", got)
				}
			}
			if c.p.ParseCount() != 1 {
				t.Fatalf("reparsed %d", c.p.ParseCount())
			}
		})
	}
}

func TestLuaScopeAtInitializer(t *testing.T) {
	const body = `local function f() return 1 end
local function g()
 do
   local f = f()
   f()
 end
 return f()
end
`
	c := managed(t, workspace{"scope.lua": body})
	const query = "SELECT c.line,d.line FROM calls c JOIN definitions d ON c.callee_id=d.id WHERE d.name='f' ORDER BY c.line;"
	if got := c.query(t, query, 3); got != "4|1\n7|1\n" {
		t.Fatalf("wrong Lua visibility %q", got)
	}
}
