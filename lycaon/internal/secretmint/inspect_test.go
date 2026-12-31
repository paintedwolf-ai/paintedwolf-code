package secretmint

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func testInspector(t *testing.T) *Inspector {
	t.Helper()
	ins, err := LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	return ins
}

func assignments(hits []Candidate) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.Assignment
	}
	return out
}

func hasAssignment(hits []Candidate, name string) bool {
	for _, h := range hits {
		if h.Assignment == name {
			return true
		}
	}
	return false
}

func TestInspectHtpasswdMintHits(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "htpasswd -b user password"})
	if !hasAssignment(hits, "htpasswd") {
		t.Fatalf("htpasswd mint must hit, assignments=%v hit=%v", assignments(hits), len(hits) > 0)
	}
}

func TestInspectMySQLUseSilent(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "mysql -p password"})
	if len(hits) != 0 {
		t.Fatalf("mysql -p is use, not mint: assignments=%v", assignments(hits))
	}
}

func TestInspectHydraAttackSilent(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "hydra -P rockyou.txt ssh://example.test"})
	if len(hits) != 0 {
		t.Fatalf("hydra dictionary is attack, not mint: assignments=%v", assignments(hits))
	}
}

// A listed value is matched whole: containing a listed word is not being one.
func TestInspectListedWordInsideStrongValueIsNotListed(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "htpasswd -b user K7password93XmQz2Lw"})
	if len(hits) != 1 || hits[0].Measurements().Listed {
		t.Fatalf("literal candidate must be present and not listed: %#v", hits)
	}
}

// Sixteen lowercase letters of ordinary words: on no list, still guessable.
func TestInspectGuessableValueHitsWithoutTheList(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "htpasswd -b user mypasswordpolicy"})
	if !hasAssignment(hits, "htpasswd") {
		t.Fatalf("guessable mint must hit: assignments=%v", assignments(hits))
	}
	if hits[0].Measurements().Listed || hits[0].Measurements().Length != 16 {
		t.Fatalf("unexpected measurements: %#v", hits[0])
	}
}

func TestInspectQuoteStripAndCaseFold(t *testing.T) {
	ins := testInspector(t)
	quoted := ins.Inspect("command", map[string]any{"command": `htpasswd -b user "password"`})
	if len(quoted) != 1 || quoted[0].Assignment != "htpasswd" || quoted[0].Value != "password" {
		t.Fatalf("quoted mint = %+v, want htpasswd=password", quoted)
	}
	folded := ins.Inspect("command", map[string]any{"command": "htpasswd -b user Password"})
	if len(folded) != 1 || folded[0].Assignment != "htpasswd" || folded[0].Value != "Password" {
		t.Fatalf("case-fold mint = %+v, want htpasswd=Password", folded)
	}
}

func TestInspectUseraddPasswordFlag(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "useradd -p password alice"})
	if !hasAssignment(hits, "-p") {
		t.Fatalf("useradd -p must hit: assignments=%v", assignments(hits))
	}
}

func TestInspectLeadingEnvAndStructuredEnv(t *testing.T) {
	ins := testInspector(t)
	leading := ins.Inspect("command", map[string]any{"command": "MYSQL_PASSWORD=password mysql"})
	if !hasAssignment(leading, "MYSQL_PASSWORD") {
		t.Fatalf("leading env mint must hit: assignments=%v", assignments(leading))
	}
	mapped := ins.Inspect("command", map[string]any{
		"command": "true",
		"env":     map[string]any{"MYSQL_PASSWORD": "password"},
	})
	if !hasAssignment(mapped, "MYSQL_PASSWORD") {
		t.Fatalf("structured env mint must hit: assignments=%v", assignments(mapped))
	}
}

func TestInspectSQLIdentifiedBy(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{
		"command": `mysql -e "ALTER USER u IDENTIFIED BY 'password'"`,
	})
	if len(hits) != 1 || hits[0].Assignment != "IDENTIFIED BY" || hits[0].Value != "password" {
		t.Fatalf("SQL mint = %+v, want single IDENTIFIED BY=password", hits)
	}

	multi := ins.Inspect("command", map[string]any{
		"command": `mysql -e "ALTER USER a IDENTIFIED BY 'first-secret'; ALTER USER b IDENTIFIED BY 'second-secret'"`,
	})
	if len(multi) != 2 || multi[0].Value != "first-secret" || multi[1].Value != "second-secret" {
		t.Fatalf("multi SQL mint = %+v, want [first-secret, second-secret]", multi)
	}

	mixed := ins.Inspect("command", map[string]any{
		"command": `mysql -e "ALTER USER a IDENTIFIED BY '{{paintedwolf-secret:123e4567-e89b-42d3-a456-426614174000}}'; ALTER USER b IDENTIFIED BY 'literal-second'"`,
	})
	if len(mixed) != 1 || mixed[0].Assignment != "IDENTIFIED BY" || mixed[0].Value != "literal-second" {
		t.Fatalf("mixed SQL mint = %+v, want literal-second after reference", mixed)
	}
}

func TestInspectTerminalSend(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("terminal_send", map[string]any{"input": "htpasswd -b user password\n"})
	if !hasAssignment(hits, "htpasswd") {
		t.Fatalf("terminal_send mint must hit: assignments=%v", assignments(hits))
	}
}

func TestHtpasswdWithoutBatchFlagSilent(t *testing.T) {
	ins := testInspector(t)
	hits := ins.Inspect("command", map[string]any{"command": "htpasswd user password"})
	if len(hits) != 0 {
		t.Fatalf("htpasswd without -b is not a line mint: assignments=%v", assignments(hits))
	}
}

func TestQuotedAfterUnicodeOffsets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		pattern string
		want    []string
	}{
		{
			name:    "plain ASCII",
			input:   "prefix LABEL 'MixedCaseValue' suffix",
			pattern: "label",
			want:    []string{"MixedCaseValue"},
		},
		{
			name:    "equal-width Unicode prefix",
			input:   `ééé LABEL "AlphaBeta" end`,
			pattern: "label",
			want:    []string{"AlphaBeta"},
		},
		{
			name:    "width-changing lowercase prefix (U+0130) keeps exact boundary before second quote",
			input:   "İİ LABEL \"ExactOriginal\" \"Other\"",
			pattern: "label",
			want:    []string{"ExactOriginal"},
		},
		{
			name:    "width-changing shrinking prefix and pattern rune (U+212A Kelvin) does not slip backward into prior quote",
			input:   "KKK 'Wrong' Key \"FoldedKeyValue\"",
			pattern: "key",
			want:    []string{"FoldedKeyValue"},
		},
		{
			name:    "multiple occurrences after Unicode prefixes",
			input:   "İİ LABEL 'FirstVal'; KK LABEL 'SecondVal'",
			pattern: "label",
			want:    []string{"FirstVal", "SecondVal"},
		},
		{
			name:    "absent marker returns no match",
			input:   "İİ OTHER \"Unmatched\"",
			pattern: "label",
			want:    nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := quotedAllAfter(tc.input, tc.pattern)
			if len(got) != len(tc.want) {
				t.Fatalf("quotedAllAfter(%q, %q) = %q, want %q", tc.input, tc.pattern, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("quotedAllAfter(%q, %q)[%d] = %q, want %q", tc.input, tc.pattern, i, got[i], tc.want[i])
				}
			}
		})
	}
}
