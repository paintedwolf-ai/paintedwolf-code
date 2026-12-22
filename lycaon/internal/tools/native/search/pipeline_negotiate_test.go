package search

import (
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/testutil"
)

func compilePushdownSpec(t *testing.T, argv []string, env map[string]string, optsFile []byte) (string, string, string, string, bool, bool, bool) {
	t.Helper()
	opts, err := fzf.ParseHostOptions(argv, env, optsFile, false)
	testutil.FailErr(t, "parse fzf host options", err)
	if opts.Filter == nil {
		t.Fatalf("expected -f/--filter in argv %v", argv)
	}
	matcher, err := fzf.NewHostMatcher(opts, *opts.Filter)
	testutil.FailErr(t, "compile fzf host matcher", err)
	spec := extractFzfPushdownSpec(opts, matcher, 1<<20, nil)
	return spec.RequiredSubseq, spec.Field1Required, spec.ExactField1Prefix, spec.ExactField1Substr,
		spec.CaseInsensitive, spec.PrefixCaseInsensitive, spec.SubstrCaseInsensitive
}

func TestExtractFzfPushdownSpecFollowsCanonicalPatternAndResolvedOptions(t *testing.T) {
	t.Run("exact mode flips quote term to fuzzy without exact substring", func(t *testing.T) {
		subseq, f1, prefix, substr, ci, _, _ := compilePushdownSpec(t, []string{"--exact", "--nth=1", "-f", "'abc"}, nil, nil)
		if subseq != "abc" || f1 != "abc" || !ci {
			t.Fatalf("got subseq=%q f1=%q ci=%v, want abc/abc/true", subseq, f1, ci)
		}
		if prefix != "" || substr != "" {
			t.Fatalf("fuzzy-flipped 'abc under --exact must not derive prefix=%q or substr=%q", prefix, substr)
		}
	})

	t.Run("exact mode unquoted term derives exact substring", func(t *testing.T) {
		subseq, f1, prefix, substr, ci, _, subCI := compilePushdownSpec(t, []string{"--exact", "--nth=1", "-f", "abc"}, nil, nil)
		if subseq != "abc" || f1 != "abc" || substr != "abc" || prefix != "" || !ci || !subCI {
			t.Fatalf("got subseq=%q f1=%q prefix=%q substr=%q ci=%v subCI=%v", subseq, f1, prefix, substr, ci, subCI)
		}
	})

	t.Run("no-extended exact keeps literal quote as exact substring", func(t *testing.T) {
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"--no-extended", "--exact", "--nth=1", "-f", "'abc"}, nil, nil)
		if subseq != "'abc" || f1 != "'abc" || substr != "'abc" || prefix != "" {
			t.Fatalf("got subseq=%q f1=%q prefix=%q substr=%q, want 'abc/'abc/\"\"/'abc", subseq, f1, prefix, substr)
		}
	})

	t.Run("escaped whitespace skips field1 narrowing while keeping full-record subsequence", func(t *testing.T) {
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"--nth=1", "-f", `foo\ bar`}, nil, nil)
		if subseq != "foo bar" {
			t.Fatalf("expected unescaped subsequence %q, got %q", "foo bar", subseq)
		}
		if f1 != "" || prefix != "" || substr != "" {
			t.Fatalf("whitespace term must not narrow field 1: f1=%q prefix=%q substr=%q", f1, prefix, substr)
		}
	})

	t.Run("OR branches are skipped while independent AND term remains necessary", func(t *testing.T) {
		subseq, f1, _, _, _, _, _ := compilePushdownSpec(t, []string{"--nth=1", "-f", "alpha | beta"}, nil, nil)
		if subseq != "" || f1 != "" {
			t.Fatalf("pure OR query must not derive pushdown: subseq=%q f1=%q", subseq, f1)
		}
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"--nth=1", "-f", "alpha | beta ^Gamma"}, nil, nil)
		if subseq != "Gamma" || f1 != "Gamma" || prefix != "Gamma" || substr != "Gamma" {
			t.Fatalf("expected independent AND term ^Gamma to be derived, got subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
		}
	})

	t.Run("negation-only produces no pushdown", func(t *testing.T) {
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"--nth=1", "-f", "!secret"}, nil, nil)
		if subseq != "" || f1 != "" || prefix != "" || substr != "" {
			t.Fatalf("negation-only query must not derive pushdown: subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
		}
	})

	t.Run("effective option sources from env and option file are respected", func(t *testing.T) {
		// FZF_DEFAULT_OPTS supplies --exact --nth=1: 'abc must flip to fuzzy AND allow field1 subsequence.
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"-f", "'abc"}, map[string]string{
			"FZF_DEFAULT_OPTS": "--exact --nth=1",
		}, nil)
		if subseq != "abc" || f1 != "abc" || prefix != "" || substr != "" {
			t.Fatalf("env --exact --nth=1 with 'abc got subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
		}

		// FZF_DEFAULT_OPTS supplies non-tab delimiter: field1 narrowing must be disabled.
		subseq, f1, prefix, substr, _, _, _ = compilePushdownSpec(t, []string{"--nth=1", "-f", "^Target"}, map[string]string{
			"FZF_DEFAULT_OPTS": "--delimiter=:",
		}, nil)
		if subseq != "Target" || f1 != "" || prefix != "" || substr != "" {
			t.Fatalf("env --delimiter=: must disable field1 narrowing, got subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
		}

		// FZF_DEFAULT_OPTS_FILE supplies --nth=1 and literal tab delimiter.
		subseq, f1, prefix, substr, _, prefCI, _ := compilePushdownSpec(t, []string{"-f", "^Target"}, map[string]string{
			"FZF_DEFAULT_OPTS_FILE": "opts.txt",
		}, []byte("--nth=1 -d '\t'"))
		if subseq != "Target" || f1 != "Target" || prefix != "Target" || substr != "Target" || prefCI {
			t.Fatalf("opts file --nth=1 -d tab got subseq=%q f1=%q prefix=%q substr=%q prefCI=%v", subseq, f1, prefix, substr, prefCI)
		}
	})

	t.Run("header-lines declines pushdown to preserve logical ordinals", func(t *testing.T) {
		subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, []string{"--header-lines=1", "--nth=1", "-f", "^Target"}, nil, nil)
		if subseq != "" || f1 != "" || prefix != "" || substr != "" {
			t.Fatalf("--header-lines=1 must leave pushdown empty: subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
		}
	})

	t.Run("with-nth declines raw pruning across argv, env, and option file", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			argv     []string
			env      map[string]string
			optsFile []byte
		}{
			{
				name: "argv repetition",
				argv: []string{"--with-nth=1,1", "-f", "abab"},
			},
			{
				name: "argv template synthesis",
				argv: []string{"--with-nth=TAG:{1}", "-f", "TAG:ab"},
			},
			{
				name: "env with-nth",
				argv: []string{"-f", "abab"},
				env:  map[string]string{"FZF_DEFAULT_OPTS": "--with-nth=1,1"},
			},
			{
				name:     "option file with-nth",
				argv:     []string{"-f", "abab"},
				env:      map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
				optsFile: []byte("--with-nth=1,1\n"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				subseq, f1, prefix, substr, _, _, _ := compilePushdownSpec(t, tc.argv, tc.env, tc.optsFile)
				if subseq != "" || f1 != "" || prefix != "" || substr != "" {
					t.Fatalf("--with-nth must decline all raw pruning: subseq=%q f1=%q prefix=%q substr=%q", subseq, f1, prefix, substr)
				}
			})
		}
	})
}

func TestExtractFzfPushdownSpecAcceptNthRequiresOriginalIndex(t *testing.T) {
	for _, tc := range []struct {
		name      string
		argv      []string
		env       map[string]string
		optsFile  []byte
		wantOrig  bool
		wantPrefx string
	}{
		{
			name:      "no accept-nth allows warm preload",
			argv:      []string{"--nth=1", "-f", "^Foo"},
			wantOrig:  false,
			wantPrefx: "Foo",
		},
		{
			name:      "argv accept-nth requires original index",
			argv:      []string{"--nth=1", "--accept-nth={n}", "-f", "^Foo"},
			wantOrig:  true,
			wantPrefx: "Foo",
		},
		{
			name:      "env accept-nth requires original index",
			argv:      []string{"-f", "^Foo"},
			env:       map[string]string{"FZF_DEFAULT_OPTS": "--nth=1 --accept-nth={n}"},
			wantOrig:  true,
			wantPrefx: "Foo",
		},
		{
			name:      "option file accept-nth requires original index",
			argv:      []string{"-f", "^Foo"},
			env:       map[string]string{"FZF_DEFAULT_OPTS_FILE": "opts.txt"},
			optsFile:  []byte("--nth=1 --accept-nth='{n}'\n"),
			wantOrig:  true,
			wantPrefx: "Foo",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := fzf.ParseHostOptions(tc.argv, tc.env, tc.optsFile, false)
			testutil.FailErr(t, "parse fzf host options", err)
			matcher, err := fzf.NewHostMatcher(opts, *opts.Filter)
			testutil.FailErr(t, "compile fzf host matcher", err)
			spec := extractFzfPushdownSpec(opts, matcher, 1<<20, nil)
			if spec.RequiresOriginalIndex != tc.wantOrig || spec.ExactField1Prefix != tc.wantPrefx {
				t.Fatalf("got RequiresOriginalIndex=%v ExactField1Prefix=%q, want %v / %q",
					spec.RequiresOriginalIndex, spec.ExactField1Prefix, tc.wantOrig, tc.wantPrefx)
			}
		})
	}
}
