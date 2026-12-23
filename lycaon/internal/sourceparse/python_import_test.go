package sourceparse

import (
	"fmt"
	"testing"
)

const (
	childImport = "from app.pkg import tools as t\n"
	childCall   = "def run(): return t.convert()\n"
	childDef    = "def convert(): return 1\n"
	childSQL    = "SELECT caller,callee,line,col,returned FROM calls WHERE callee='app.pkg.tools.convert';"
	childRow    = "app.pkg.use.run|app.pkg.tools.convert|2|19|1\n"
)

func childFixture(size int) workspace {
	w := workspace{"app/__init__.py": "VERSION = 1\n", "app/pkg/__init__.py": "", "app/pkg/tools.py": childDef, "app/pkg/use.py": childImport + childCall}
	for len(w) < size {
		w[fmt.Sprintf("f%d.py", len(w))] = "# padding\n"
	}
	return w
}

func TestPythonPackageCallIdentity(t *testing.T) {
	for _, n := range []int{31, 32, 33} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := childFixture(n)
			c := managed(t, w)
			for _, stmt := range []string{childImport, "from . import tools as t\n"} {
				w["app/pkg/use.py"] = stmt + childCall
				if got := c.query(t, childSQL, 0); got != childRow {
					t.Fatalf("projected call %q for %q", got, stmt)
				}
				const full = "SELECT c.caller,c.callee,c.line,c.col,c.returned FROM calls c JOIN refs r ON r.id=c.site_id AND r.target_id=c.callee_id JOIN edges e ON e.evidence_id=r.id AND e.target_id=r.target_id AND e.source_id=c.caller_id AND e.kind='invokes' JOIN definitions d ON d.id=r.target_id WHERE d.path='app/pkg/tools.py';"
				// refs and edges have partial construct coverage even for proven sites.
				if got := c.query(t, full, 3); got != childRow {
					t.Fatalf("full graph identity %q for %q", got, stmt)
				}
			}
			w["app/pkg/use.py"] = "from app.pkg import tools\ndef run(): return tools.convert() + tools.convert()\n"
			const twice = "SELECT count(DISTINCT site_id),count(DISTINCT col),count(DISTINCT callee_id),max(returned) FROM calls WHERE callee='app.pkg.tools.convert';"
			if got := c.query(t, twice, 0); got != "2|2|1|0\n" {
				t.Fatalf("same-line sites %q", got)
			}
			if c.p.ParseCount() != uint64(n+2) {
				t.Fatalf("extra parses %d", c.p.ParseCount())
			}
		})
	}
}

func TestPythonPackageCallRebinds(t *testing.T) {
	for _, n := range []int{4, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := childFixture(n)
			c := managed(t, w)
			parses := uint64(n)
			check := func(want string, status int) {
				t.Helper()
				for range 2 {
					if got := c.query(t, childSQL, status); got != want || c.p.ParseCount() != parses {
						t.Fatalf("got %q want %q, parses=%d want %d", got, want, c.p.ParseCount(), parses)
					}
				}
			}
			check(childRow, 0)
			for _, mut := range []struct{ file, text string }{
				{"app/pkg/__init__.py", "tools = alternate\n"},
				{"app/pkg/__init__.py", "from elsewhere import tools\n"},
				{"app/pkg/__init__.py", "def __getattr__(name): return alternate\n"},
				{"app/pkg/__init__.py", "invalid=(\n"},
				{"app/__init__.py", "__path__ = []\n"},
				{"app/pkg/tools.py", childDef + "convert = alternate\n"},
				{"app/pkg/tools.py", childDef + childDef},
				{"app/pkg/tools.py", "class convert: pass\n"},
				{"app/pkg/tools.py", childDef + "class convert: pass\n"},
				{"app/pkg/__init__.py", "'docs'; tools = replacement\n"},
				{"app/pkg/__init__.py", "('docs', tools)\n"},
				{"other.py", "import app.pkg.tools as api\ndef change(): api.convert = changed\n"},
				{"other.py", "from app.pkg import tools as api\ndef change(): delattr(api,'convert')\n"},
				{"app/pkg/tools.py", "if enabled:\n    " + childDef},
				{"app/pkg/tools/__init__.py", childDef},
				{"app/pkg.py", "pass\n"},
				{"app.py", "pass\n"},
			} {
				old, ok := w[mut.file]
				w[mut.file] = mut.text
				parses++
				check("", 3)
				if ok {
					w[mut.file] = old
				} else {
					delete(w, mut.file)
				}
				check(childRow, 0)
			}
			delete(w, "app/__init__.py")
			check("", 3)
		})
	}
}

func TestPythonPackageCallCounterexamples(t *testing.T) {
	for _, n := range []int{4, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := childFixture(n)
			c := managed(t, w)
			for _, src := range []string{
				childImport + "def run(t): return t.convert()\n",
				childImport + "def run(t: object): return t.convert()\n",
				childImport + "def run():\n t = alternate\n return t.convert()\n",
				childImport + "def run():\n for t in items:\n  t.convert()\n",
				childImport + "t.convert = other\n" + childCall,
				childImport + "def patch(): t.convert = other\n" + childCall,
				childImport + "def patch(): setattr(t, 'convert', other)\n" + childCall,
				childImport + "def patch(): delattr(t, 'convert')\n" + childCall,
				childImport + "def patch(): del t.convert\n" + childCall,
				childImport + "from elsewhere import *\n" + childCall,
				childImport + childImport + childCall,
				childImport + "def run(): return t.child.convert()\n",
				"from ...app.pkg import tools as t\n" + childCall,
				"if active:\n " + childImport + childCall,
			} {
				w["app/pkg/use.py"] = src
				if got := c.query(t, childSQL, 3); got != "" {
					t.Fatalf("false binding %q for %q", got, src)
				}
				if got := c.query(t, "SELECT count(*) FROM calls JOIN refs r ON r.id=calls.site_id;", 3); got != "0\n" {
					t.Fatalf("false reference %q for %q", got, src)
				}
			}
		})
	}
}

func TestPythonModuleIsolationAcrossLanguages(t *testing.T) {
	for _, n := range []int{4, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := childFixture(n)
			w["app/pkg/tools.js"] = "export function convert(){return 3;}\n"
			c := managed(t, w)
			for _, path := range []string{"app/pkg/tools.py", "app/pkg/tools/__init__.py"} {
				delete(w, "app/pkg/tools.py")
				w[path] = childDef
				for _, init := range []string{"", "pass\n", "'package docs'\n", "'package docs'\npass\n"} {
					w["app/pkg/__init__.py"] = init
					t.Logf("child %s parent %q", path, init)
					if got := c.query(t, childSQL, 0); got != childRow {
						t.Fatalf("lost exact package binding %q", got)
					}
					if got := c.query(t, "SELECT d.path FROM calls c JOIN definitions d ON d.id=c.callee_id JOIN refs r ON r.id=c.site_id AND r.target_id=d.id;", 3); got != path+"\n" {
						t.Fatalf("wrong child declaration %q", got)
					}
				}
			}
		})
	}
}
