package sourceparse

import (
	"slices"
	"testing"
)

func TestCrateVisibilityAcrossFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		modifier                string
		inside, cousin, outside bool
	}{
		{"pub", true, true, true},
		{"pub(crate)", true, true, false},
		{"pub(super)", true, false, false},
		{"pub(in crate::a::b)", true, false, false},
		{"pub(self)", false, false, false},
		{"", false, false, false},
	} {
		t.Run(tc.modifier, func(t *testing.T) {
			t.Parallel()
			const inside = "use crate::a::b::defs::f;\nfn g() { f(); }\n"
			const defs = "src/a/b/defs.rs"
			w := workspace{
				"Cargo.toml":      "[package]\nname = \"shop\"\nversion = \"1.0.0\"\nedition = \"2021\"\n",
				"src/lib.rs":      "pub mod a;\n",
				"src/a.rs":        "pub mod b;\nmod cousin;\n",
				"src/a/b.rs":      "pub mod defs;\nmod user;\n",
				defs:              tc.modifier + " fn f() {}\n" + tc.modifier + " struct T;\n" + tc.modifier + " const N: u32 = 1;\n",
				"src/a/b/user.rs": inside,
				"src/a/cousin.rs": inside,
				"src/main.rs":     "use shop::a::b::defs::f;\nfn main() { f(); }\n",
			}
			var want []string
			for file, visible := range map[string]bool{"src/a/b/user.rs": tc.inside, "src/a/cousin.rs": tc.cousin, "src/main.rs": tc.outside} {
				target := "import_binding"
				if visible {
					target = "function " + defs + ":1"
				}
				want = append(want, file+":2 "+target)
			}
			slices.Sort(want)
			if got := callTargets(t, w); !slices.Equal(got, want) {
				t.Errorf("calls %v, want %v", got, want)
			}
			exports := records(t, loadTables(t, w, "exports"), "exports")
			for _, name := range []string{"f", "T", "N"} {
				count := 0
				for _, e := range exports {
					if e["name"] == name {
						count++
					}
				}
				if (count == 1) != tc.outside || count > 1 {
					t.Errorf("%d exports of %s, public = %t", count, name, tc.outside)
				}
			}
			assertStoredRows(t, w)
		})
	}
}
