package projectroot

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSessionAddress(t *testing.T) {
	cases := []struct {
		raw     string
		wantRel string
		wantOK  bool
	}{
		{raw: "@scratch", wantRel: "", wantOK: true},
		{raw: "@scratch/", wantRel: "", wantOK: true},
		{raw: "@scratch/notes.md", wantRel: "notes.md", wantOK: true},
		{raw: "  @Scratch/a/b.txt ", wantOK: false},
		{raw: "@Scratch/a/b.txt ", wantRel: "a/b.txt ", wantOK: true},
		{raw: "@SCRATCH/../x", wantRel: "../x", wantOK: true},
		{raw: "@scratchpad/x", wantOK: false},
		{raw: "@ scratch/x", wantOK: false},
		{raw: "@docs/x", wantOK: false},
		{raw: "scratch/x", wantOK: false},
		{raw: "/tmp/scratch", wantOK: false},
		{raw: "", wantOK: false},
	}
	for _, tc := range cases {
		area, rel, ok := SessionAddress(tc.raw)
		if ok && area != "scratch" {
			t.Fatalf("unexpected session area %q", area)
		}
		if ok != tc.wantOK || rel != tc.wantRel {
			t.Errorf("SessionAddress(%q) = (%q, %v), want (%q, %v)", tc.raw, rel, ok, tc.wantRel, tc.wantOK)
		}
	}
}

func TestSessionPath(t *testing.T) {
	dir := filepath.FromSlash("/state/scratch/chat-1")
	cases := []struct {
		rel     string
		want    string
		escapes bool
	}{
		{rel: "", want: dir},
		{rel: ".", want: dir},
		{rel: "notes.md", want: filepath.Join(dir, "notes.md")},
		{rel: "a/./b/../c.txt", want: filepath.Join(dir, "a", "c.txt")},
		{rel: "..", escapes: true},
		{rel: "../chat-2/x", escapes: true},
		{rel: "a/../../x", escapes: true},
		{rel: "/etc/passwd", escapes: true},
	}
	for _, tc := range cases {
		got, err := SessionPath(dir, tc.rel)
		if tc.escapes {
			if !errors.Is(err, ErrPathEscape) {
				t.Errorf("SessionPath(%q) err = %v, want ErrPathEscape", tc.rel, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("SessionPath(%q) = (%q, %v), want %q", tc.rel, got, err, tc.want)
		}
	}
	if _, err := SessionPath("relative/dir", "x"); err == nil {
		t.Error("SessionPath with a relative folder: want error")
	}
}

func TestOutputNamespaceIsReservedAndPreservesNames(t *testing.T) {
	for _, raw := range []string{"@output/a.stdout", "@OUTPUT/a.stdout"} {
		area, rel, ok := SessionAddress(raw)
		if !ok || area != VirtualOutputLabel || rel != "a.stdout" {
			t.Fatalf("address=%q/%q/%v", area, rel, ok)
		}
	}
	if !IsVirtualRootLabel("output") {
		t.Fatal("output could shadow a host namespace")
	}
}

func TestSessionAddressDollarAndBracedForms(t *testing.T) {
	cases := []struct {
		raw      string
		wantArea string
		wantRel  string
		wantOK   bool
	}{
		{raw: "$scratch", wantArea: "scratch", wantRel: "", wantOK: true},
		{raw: "$scratch/", wantArea: "scratch", wantRel: "", wantOK: true},
		{raw: "$scratch/dashboard.json", wantArea: "scratch", wantRel: "dashboard.json", wantOK: true},
		{raw: "${scratch}", wantArea: "scratch", wantRel: "", wantOK: true},
		{raw: "${scratch}/dashboard.json", wantArea: "scratch", wantRel: "dashboard.json", wantOK: true},
		{raw: "$SCRATCH/a/b.txt ", wantArea: "scratch", wantRel: "a/b.txt ", wantOK: true},
		{raw: "$output", wantArea: "output", wantRel: "", wantOK: true},
		{raw: "$output/cmd.stdout", wantArea: "output", wantRel: "cmd.stdout", wantOK: true},
		{raw: "${output}/cmd.stdout", wantArea: "output", wantRel: "cmd.stdout", wantOK: true},
		{raw: "${Output}/cmd.stdout", wantArea: "output", wantRel: "cmd.stdout", wantOK: true},
		{raw: "$HOME/foo", wantOK: false},
		{raw: "${PATH}/bin", wantOK: false},
		{raw: "$scratchpad/x", wantOK: false},
		{raw: "${scratch}extra/x", wantOK: false},
		{raw: " $scratch/x", wantOK: false},
	}
	for _, tc := range cases {
		area, rel, ok := SessionAddress(tc.raw)
		if ok != tc.wantOK || area != tc.wantArea || rel != tc.wantRel {
			t.Errorf("SessionAddress(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.raw, area, rel, ok, tc.wantArea, tc.wantRel, tc.wantOK)
		}
	}
}

func TestSessionAreasMappingRoundTrip(t *testing.T) {
	areas := SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq",
		Output:  "/Users/me/.config/paintedwolf-dev/output/u7jt4kczqq",
	}
	for _, raw := range []string{"@scratch/dashboard.json", "$scratch/dashboard.json", "${scratch}/dashboard.json"} {
		got, ok := areas.ToOutsideRel(raw)
		want := "Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq/dashboard.json"
		if !ok || got != want {
			t.Errorf("ToOutsideRel(%q) = (%q, %v), want (%q, true)", raw, got, ok, want)
		}
		if disp, ok := areas.DisplayAbs(OutsideAbs(got), "@"); !ok || disp != "@scratch/dashboard.json" {
			t.Errorf("DisplayAbs(OutsideAbs(%q), @) = (%q, %v)", got, disp, ok)
		}
		if disp, ok := areas.DisplayAbs(OutsideAbs(got), "$"); !ok || disp != "$scratch/dashboard.json" {
			t.Errorf("DisplayAbs(OutsideAbs(%q), $) = (%q, %v)", got, disp, ok)
		}
	}
	if got, ok := areas.ToOutsideRel("$scratch"); !ok || got != "Users/me/.config/paintedwolf-dev/scratch/u7jt4kczqq" {
		t.Errorf("ToOutsideRel($scratch) = (%q, %v)", got, ok)
	}
	if got, ok := areas.ToOutsideRel("$output/prog.stdout"); !ok || got != "Users/me/.config/paintedwolf-dev/output/u7jt4kczqq/prog.stdout" {
		t.Errorf("ToOutsideRel($output/prog.stdout) = (%q, %v)", got, ok)
	}
	for _, bad := range []string{"@scratch/../other", "$scratch/../other", "@scratch/\x00", "$HOME/foo"} {
		if got, ok := areas.ToOutsideRel(bad); ok {
			t.Errorf("ToOutsideRel(%q) = (%q, true), want false", bad, got)
		}
	}
	if got, ok := (SessionAreas{}).ToOutsideRel("@scratch/x"); ok {
		t.Errorf("empty SessionAreas mapped to %q", got)
	}
}

func TestMemoizeSessionAreas(t *testing.T) {
	nilMemo := MemoizeSessionAreas(nil)
	if got := nilMemo("s1"); got != (SessionAreas{}) {
		t.Fatalf("nilMemo(s1) = %+v, want zero", got)
	}

	calls := map[string]int{}
	byID := map[string]SessionAreas{
		"parent": {Scratch: "/state/scratch/parent", Output: "/state/output/parent"},
		"worker": {Scratch: "/state/scratch/worker", Output: "/state/output/worker"},
	}
	memo := MemoizeSessionAreas(func(id string) SessionAreas {
		calls[id]++
		return byID[id]
	})

	if got := memo("   "); got != (SessionAreas{}) {
		t.Fatalf("blank id = %+v, want zero", got)
	}
	if got := memo("parent"); got != byID["parent"] {
		t.Fatalf("memo(parent) = %+v, want %+v", got, byID["parent"])
	}
	if got := memo(" parent "); got != byID["parent"] {
		t.Fatalf("memo(trimmed parent) = %+v, want %+v", got, byID["parent"])
	}
	if got := memo("worker"); got != byID["worker"] {
		t.Fatalf("memo(worker) = %+v, want %+v", got, byID["worker"])
	}
	if got := memo("missing"); got != (SessionAreas{}) {
		t.Fatalf("memo(missing) = %+v, want zero", got)
	}
	if got := memo("missing"); got != (SessionAreas{}) {
		t.Fatalf("memo(missing cached) = %+v, want zero", got)
	}
	if calls["parent"] != 1 || calls["worker"] != 1 || calls["missing"] != 1 {
		t.Fatalf("lookup call counts = %+v, want 1 per distinct session", calls)
	}
}
