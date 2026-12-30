package sourceparse

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

// A Python module is named from the parent of its highest regular package,
// whatever directories hold that root, including through namespace
// portions, and stays importable by its path from the attached root. Both projections agree, and package changes
// rename cached modules.
func TestPythonModulesNamedFromImportRoot(t *testing.T) {
	for _, root := range []string{"", "src/", "lib/python/"} {
		for _, n := range []int{8, 32} {
			t.Run(fmt.Sprintf("%q/%d", root, n), func(t *testing.T) {
				w := workspace{
					root + "pkg/__init__.py":     "",
					root + "pkg/core.py":         "def f(): return 1\n",
					root + "pkg/sub/__init__.py": "",
					root + "pkg/sub/leaf.py":     "from ..core import f\ndef g(): return f()\n",
					root + "pkg/portion/mid.py":  "from ..core import f\ndef m(): return f()\n",
					"consumer.py":                "from pkg.core import f\ndef h(): return f()\n",
				}
				callers := []string{"consumer.h", "pkg.portion.mid.m", "pkg.sub.leaf.g"}
				if root != "" {
					w["whole.py"] = "from " + strings.ReplaceAll(root, "/", ".") + "pkg.core import f\ndef k(): return f()\n"
					callers = append(callers, "whole.k")
				}
				pad(w, n)
				c := managed(t, w)
				if got := anyStatus(t, c, "SELECT qualified_name FROM definitions WHERE name='f'"); got != "pkg.core.f\n" {
					t.Fatalf("module named %q", got)
				}
				if got := c.query(t, "SELECT caller FROM calls WHERE callee='pkg.core.f' ORDER BY caller", 0); got != strings.Join(callers, "\n")+"\n" {
					t.Fatalf("callers %q, want %q", got, callers)
				}
				if root == "" {
					return
				}
				// Without regular packages the modules are named by their path.
				delete(w, root+"pkg/__init__.py")
				delete(w, root+"pkg/sub/__init__.py")
				prefix := strings.ReplaceAll(root, "/", ".")
				want := prefix + "pkg.sub.leaf.g|" + prefix + "pkg.core.f\n"
				if got := anyStatus(t, c, "SELECT caller,callee FROM calls WHERE path='"+root+"pkg/sub/leaf.py'"); got != want {
					t.Fatalf("call after package removal %q, want %q", got, want)
				}
			})
		}
	}
}

// Without regular packages, a module is named by its path from the attached
// root. Two import roots supplying one module name prove neither.
func TestPythonModuleNamesStayHonest(t *testing.T) {
	for _, n := range []int{8, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := workspace{"ns/part/mod.py": "def f(): return 1\n", "consumer.py": "from ns.part.mod import f\ndef h(): return f()\n"}
			pad(w, n)
			c := managed(t, w)
			if got := c.query(t, "SELECT caller,callee FROM calls WHERE callee='ns.part.mod.f'", 0); got != "consumer.h|ns.part.mod.f\n" {
				t.Fatalf("namespace call %q", got)
			}
			w = workspace{"consumer.py": "from pkg.core import f\ndef h(): return f()\n"}
			for _, root := range []string{"src/", "lib/"} {
				w[root+"pkg/__init__.py"] = ""
				w[root+"pkg/core.py"] = "def f(): return 1\n"
			}
			pad(w, n)
			c = managed(t, w)
			if got := anyStatus(t, c, "SELECT count(*) FROM calls WHERE path='consumer.py'"); got != "0\n" {
				t.Fatalf("ambiguous module bound %q calls", got)
			}
			if got := anyStatus(t, c, "SELECT count(*) FROM unresolved_calls WHERE path='consumer.py' AND spelling='f'"); got != "1\n" {
				t.Fatalf("ambiguous module site %q", got)
			}
		})
	}
}

func pad(w workspace, n int) {
	for i := 0; len(w) < n; i++ {
		w[fmt.Sprintf("pad/p%d.py", i)] = "# padding\n"
	}
}

// anyStatus returns the rows of a read whose completeness the case does not
// constrain.
func anyStatus(t *testing.T, c *command, sql string) string {
	t.Helper()
	c.generation++
	var out, stderr bytes.Buffer
	res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{"/db/sample.db", sql}, Stdout: &out, Stderr: &stderr, Broker: c.broker, Budget: c, OperationID: fmt.Sprint(c.generation)})
	if err != nil || res.Status != 0 && res.Status != 3 {
		t.Fatalf("SQL %s: status %d; err=%v stderr=%s", sql, res.Status, err, &stderr)
	}
	return out.String()
}
