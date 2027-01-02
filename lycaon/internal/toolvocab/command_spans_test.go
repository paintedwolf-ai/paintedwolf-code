package toolvocab

import (
	"slices"
	"testing"
)

func TestSplitCommandChainPreservesQuotesAndHeredocs(t *testing.T) {
	heredoc := "sqlite3 \"$db/records.db\" <<'SQL'\nINSERT INTO workers(name, brief) VALUES ('a;b', 'c | d && e');\nSELECT name FROM workers;\nSQL"
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "plain chain",
			raw:  "git status && git diff | head -n 5; echo done || true",
			want: []string{"git status", "git diff", "head -n 5", "echo done", "true"},
		},
		{
			name: "quoted separators",
			raw:  `sqlite3 "$db/records.db" "SELECT 1; SELECT 2" && echo 'a | b && c'`,
			want: []string{`sqlite3 "$db/records.db" "SELECT 1; SELECT 2"`, `echo 'a | b && c'`},
		},
		{
			name: "heredoc with semicolons",
			raw:  heredoc,
			want: []string{heredoc},
		},
		{
			name: "heredoc followed by chained command",
			raw:  heredoc + "\ngit status && pwd",
			want: []string{heredoc + "\ngit status", "pwd"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitCommandChain(tc.raw)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("SplitCommandChain(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestSplitHeredoc(t *testing.T) {
	seg := "sqlite3 \"$db/records.db\" <<'SQL'\nINSERT INTO workers(name) VALUES ('a');\nSQL"
	header, body, ok := SplitHeredoc(seg)
	if !ok {
		t.Fatal("expected heredoc to be detected")
	}
	if header != `sqlite3 "$db/records.db"` {
		t.Fatalf("header = %q, want %q", header, `sqlite3 "$db/records.db"`)
	}
	if body != "INSERT INTO workers(name) VALUES ('a');" {
		t.Fatalf("body = %q", body)
	}
}
