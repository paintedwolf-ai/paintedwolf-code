package commandsurface

import (
	"strings"
	"testing"
)

func TestCommandIdentityRejectsBraceAndDollarEscapeExpansion(t *testing.T) {
	t.Parallel()

	// Negative (#230): huge/overflowing brace sequences must NOT enter expand.Fields / bracesSeqRec;
	// CommandIdentity must classify them as non-static "program:" without expanding.
	for _, cmd := range []string{
		"echo {1..99999999999999999999}",
		"echo {a..z..999999999999}",
		"echo {1..1000000000}",
	} {
		id := CommandIdentity(cmd)
		if !strings.HasPrefix(id, "program:") {
			t.Fatalf("CommandIdentity(%q) = %q, want program: prefix (must bypass expand.Fields)", cmd, id)
		}
	}

	// Negative (#232): ANSI-C dollar-single-quoted escapes must NOT enter expand.Fields / expand.Format;
	// CommandIdentity must classify them as non-static "program:".
	for _, cmd := range []string{
		`echo $'\U00110000'`,
		`echo $'\UFFFFFFFF'`,
		`echo $'\x1FF'`,
	} {
		id := CommandIdentity(cmd)
		if !strings.HasPrefix(id, "program:") {
			t.Fatalf("CommandIdentity(%q) = %q, want program: prefix (must bypass expand.Format)", cmd, id)
		}
	}

	// Positive control: ordinary static command normalizes to "argv:" and matches equivalent quoting.
	id := CommandIdentity(`echo "hello world"`)
	if !strings.HasPrefix(id, "argv:") {
		t.Fatalf("CommandIdentity(static) = %q, want argv: prefix", id)
	}
	if !SameCommandLine(`echo "hello world"`, `echo 'hello world'`) {
		t.Fatal("SameCommandLine did not match equivalently quoted static commands")
	}
}
