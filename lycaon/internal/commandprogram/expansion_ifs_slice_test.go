package commandprogram

import (
	"bytes"
	"errors"
	"math"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStarExpansionJoinsWithFirstIFSCharacter(t *testing.T) {
	cases := []struct {
		name    string
		program string
		want    []string
	}{
		{
			name:    "quoted array star with multi-char IFS",
			program: `IFS=":-"; arr=("x:y" z); echo "${arr[*]}"`,
			want:    []string{"echo", "x:y:z"},
		},
		{
			name:    "quoted array star with empty IFS",
			program: `IFS=""; arr=(alpha beta gamma); echo "${arr[*]}"`,
			want:    []string{"echo", "alphabetagamma"},
		},
		{
			name:    "quoted array star with unset IFS",
			program: `unset IFS; arr=(alpha beta); echo "${arr[*]}"`,
			want:    []string{"echo", "alpha beta"},
		},
		{
			name:    "quoted array star with multibyte UTF-8 IFS",
			program: `IFS="—"; arr=(a b c); echo "${arr[*]}"`,
			want:    []string{"echo", "a—b—c"},
		},
		{
			name:    "quoted empty array star produces single empty field",
			program: `IFS=,; arr=(); echo "${arr[*]}"`,
			want:    []string{"echo", ""},
		},
		{
			name:    "scalar assignment from star uses IFS",
			program: `IFS=,; arr=(a b c); s="${arr[*]}"; echo "$s"`,
			want:    []string{"echo", "a,b,c"},
		},
		{
			name:    "scalar assignment from unquoted star uses IFS",
			program: `IFS=,; arr=(a b c); s=${arr[*]}; echo "$s"`,
			want:    []string{"echo", "a,b,c"},
		},
		{
			name:    "scalar assignment from empty IFS star concatenates",
			program: `IFS=""; arr=(a b c); s="${arr[*]}"; echo "$s"`,
			want:    []string{"echo", "abc"},
		},
		{
			name:    "scalar assignment from at-sign keeps space joiner",
			program: `IFS=,; arr=(a b c); s="${arr[@]}"; echo "$s"`,
			want:    []string{"echo", "a b c"},
		},
		{
			name:    "unquoted array star with comma IFS preserves spaces inside elements",
			program: `IFS=,; arr=("a b" "c,d"); echo ${arr[*]}`,
			want:    []string{"echo", "a b", "c", "d"},
		},
		{
			name:    "unquoted array at-sign with empty IFS keeps elements separate",
			program: `IFS=""; arr=("a b" "" c); echo ${arr[@]}`,
			want:    []string{"echo", "a b", "c"},
		},
		{
			name:    "unquoted array star with empty IFS keeps elements separate",
			program: `IFS=""; arr=("a b" "" c); echo ${arr[*]}`,
			want:    []string{"echo", "a b", "c"},
		},
		{
			name:    "operator default on array star uses IFS",
			program: `IFS=,; arr=(a b c); echo "${arr[*]:-fallback}"`,
			want:    []string{"echo", "a,b,c"},
		},
	}

	bashPath := findModernBash()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			out, err := f.run(t, t.Context(), tc.program)
			if err != nil || out.Status != 0 {
				t.Fatalf("program outcome=%+v err=%v", out, err)
			}
			raw := f.log.rawArgv()
			if len(raw) != 1 || !reflect.DeepEqual(raw[0], tc.want) {
				t.Fatalf("argv = %q, want %q", raw, [][]string{tc.want})
			}
			if bashPath != "" {
				bashGot := runBashArgv(t, bashPath, tc.program)
				if !reflect.DeepEqual(raw[0][1:], bashGot) {
					t.Fatalf("evaluator args %q differ from bash %q", raw[0][1:], bashGot)
				}
			}
		})
	}
}

func TestPositionalStarExpansionJoinsWithFirstIFSCharacter(t *testing.T) {
	positional := []string{"a b", "c", "d"}
	cases := []struct {
		name     string
		setIFS   func(t *testing.T, scope *Variables)
		bashStmt string
		word     string
		want     []string
	}{
		{
			name:     "quoted positional star with comma IFS",
			setIFS:   func(t *testing.T, s *Variables) { testutil.FailErr(t, "set IFS", s.Assign(t.Context(), "IFS", ",")) },
			bashStmt: `set -- "a b" c d; IFS=,; echo "$*"`,
			word:     `: "$*"`,
			want:     []string{"a b,c,d"},
		},
		{
			name:     "quoted positional star with empty IFS",
			setIFS:   func(t *testing.T, s *Variables) { testutil.FailErr(t, "set IFS", s.Assign(t.Context(), "IFS", "")) },
			bashStmt: `set -- "a b" c d; IFS=""; echo "$*"`,
			word:     `: "$*"`,
			want:     []string{"a bcd"},
		},
		{
			name:     "quoted positional star with unset IFS",
			setIFS:   func(_ *testing.T, s *Variables) { s.Unset("IFS") },
			bashStmt: `set -- "a b" c d; unset IFS; echo "$*"`,
			word:     `: "$*"`,
			want:     []string{"a b c d"},
		},
		{
			name:     "unquoted positional star with empty IFS keeps arguments separate",
			setIFS:   func(t *testing.T, s *Variables) { testutil.FailErr(t, "set IFS", s.Assign(t.Context(), "IFS", "")) },
			bashStmt: `set -- "a b" c d; IFS=""; echo $*`,
			word:     `: $*`,
			want:     []string{"a b", "c", "d"},
		},
	}

	bashPath := findModernBash()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := testMemory(t)
			scope := testScope(t, memory, nil, positional...)
			tc.setIFS(t, scope)
			expander, _ := fixtureExpander(t, commandsurface.OSGlobFiles{Dir: t.TempDir()}, memory)
			got := fieldValues(t, expander, scope, parsedWords(t, tc.word)[1:])
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("fields = %q, want %q", got, tc.want)
			}
			if bashPath != "" {
				bashGot := runBashArgv(t, bashPath, tc.bashStmt)
				if !reflect.DeepEqual(got, bashGot) {
					t.Fatalf("expander args %q differ from bash %q", got, bashGot)
				}
			}
		})
	}
}

func TestSparseArraySliceFollowsIndexedBashSemantics(t *testing.T) {
	setup := `a[2]=two; a[5]=five; a[10]=ten; `
	cases := []struct {
		name    string
		program string
		want    []string
	}{
		{"offset 0", setup + `echo "${a[@]:0}"`, []string{"echo", "two", "five", "ten"}},
		{"offset at first index", setup + `echo "${a[@]:2}"`, []string{"echo", "two", "five", "ten"}},
		{"offset inside first gap", setup + `echo "${a[@]:3}"`, []string{"echo", "five", "ten"}},
		{"offset at middle index", setup + `echo "${a[@]:5}"`, []string{"echo", "five", "ten"}},
		{"offset inside second gap", setup + `echo "${a[@]:6}"`, []string{"echo", "ten"}},
		{"offset past max index", setup + `echo "${a[@]:11}"`, []string{"echo"}},
		{"offset inside gap with length 1", setup + `echo "${a[@]:3:1}"`, []string{"echo", "five"}},
		{"offset inside gap with length 2", setup + `echo "${a[@]:3:2}"`, []string{"echo", "five", "ten"}},
		{"offset 0 with length 2", setup + `echo "${a[@]:0:2}"`, []string{"echo", "two", "five"}},
		{"zero length", setup + `echo "${a[@]:2:0}"`, []string{"echo"}},
		{"negative offset -1", setup + `echo "${a[@]: -1}"`, []string{"echo", "ten"}},
		{"negative offset -2 lands in gap before max", setup + `echo "${a[@]: -2}"`, []string{"echo", "ten"}},
		{"negative offset -6 lands on index 5", setup + `echo "${a[@]: -6}"`, []string{"echo", "five", "ten"}},
		{"negative offset -7 lands in gap before 5", setup + `echo "${a[@]: -7}"`, []string{"echo", "five", "ten"}},
		{"negative offset -9 lands on index 2", setup + `echo "${a[@]: -9}"`, []string{"echo", "two", "five", "ten"}},
		{"negative offset -11 lands on 0", setup + `echo "${a[@]: -11}"`, []string{"echo", "two", "five", "ten"}},
		{"negative offset -12 before zero is empty", setup + `echo "${a[@]: -12}"`, []string{"echo"}},
		{"negative offset -6 with length 1", setup + `echo "${a[@]: -6:1}"`, []string{"echo", "five"}},
		{"sparse star slice with custom IFS", setup + `IFS=,; echo "${a[*]:3}"`, []string{"echo", "five,ten"}},
		{"sparse star negative slice with empty IFS", setup + `IFS=""; echo "${a[*]: -6:2}"`, []string{"echo", "fiveten"}},
		{"dense array slice", `d=(one two three); echo "${d[@]:1}" "${d[@]: -2:1}"`, []string{"echo", "two", "three", "two"}},
		{"empty array slice", `e=(); echo "${e[@]:0}" "${e[@]: -1}"`, []string{"echo"}},
	}

	bashPath := findModernBash()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			out, err := f.run(t, t.Context(), tc.program)
			if err != nil || out.Status != 0 {
				t.Fatalf("program outcome=%+v err=%v", out, err)
			}
			raw := f.log.rawArgv()
			if len(raw) != 1 || !reflect.DeepEqual(raw[0], tc.want) {
				t.Fatalf("argv = %q, want %q", raw, [][]string{tc.want})
			}
			if bashPath != "" {
				bashGot := runBashArgv(t, bashPath, tc.program)
				if !reflect.DeepEqual(raw[0][1:], bashGot) {
					t.Fatalf("evaluator args %q differ from bash %q", raw[0][1:], bashGot)
				}
			}
		})
	}
}

func TestSparseArraySliceAtMaxInt64DoesNotOverflow(t *testing.T) {
	memory := testMemory(t)
	vars := testScope(t, memory, nil)
	testutil.FailErr(t, "set max index", vars.assignIndex(t.Context(), "a", math.MaxInt64, scalarAssignment{value: "last"}, false))
	expander, _ := fixtureExpander(t, commandsurface.OSGlobFiles{Dir: t.TempDir()}, memory)
	got := fieldValues(t, expander, vars, parsedWords(t, `: "${a[@]: -1}"`)[1:])
	if !reflect.DeepEqual(got, []string{"last"}) {
		t.Fatalf("slice at MaxInt64 with -1 = %q, want [last]", got)
	}
	got = fieldValues(t, expander, vars, parsedWords(t, `: "${a[@]: -2}"`)[1:])
	if !reflect.DeepEqual(got, []string{"last"}) {
		t.Fatalf("slice at MaxInt64 with -2 = %q, want [last]", got)
	}
}

func TestSparseArraySliceRejectsNegativeLength(t *testing.T) {
	memory := testMemory(t)
	vars := testScope(t, memory, nil)
	testutil.FailErr(t, "set sparse element", vars.assignIndex(t.Context(), "a", 5, scalarAssignment{value: "five"}, false))
	expander, _ := fixtureExpander(t, commandsurface.OSGlobFiles{Dir: t.TempDir()}, memory)
	_, err := expander.ExpandFields(t.Context(), vars, parsedWords(t, `: "${a[@]:5: -1}"`)[1])
	var expErr *ExpansionError
	if !errors.As(err, &expErr) || expErr.Code != policycode.CommandOperandInvalid {
		t.Fatalf("negative slice length error = %v, want %v", err, policycode.CommandOperandInvalid)
	}
}

// findModernBash returns a bash >= 4.2 binary on PATH (which supports negative
// array slice offsets), or empty string if only an older bash is installed.
func findModernBash() string {
	path, err := exec.LookPath("bash")
	if err != nil {
		return ""
	}
	out, err := exec.Command(path, "-c", `printf '%s.%s' "${BASH_VERSINFO[0]}" "${BASH_VERSINFO[1]}"`).Output()
	if err != nil {
		return ""
	}
	majorStr, minorStr, ok := strings.Cut(strings.TrimSpace(string(out)), ".")
	if !ok {
		return ""
	}
	major, err1 := strconv.Atoi(majorStr)
	minor, err2 := strconv.Atoi(minorStr)
	if err1 != nil || err2 != nil || major < 4 || (major == 4 && minor < 2) {
		return ""
	}
	return path
}

// runBashArgv runs program in real bash with echo overridden to print each
// argument NUL-terminated, returning the exact argument vector bash produced.
func runBashArgv(t *testing.T, bashPath, program string) []string {
	t.Helper()
	script := `echo() { for __a in "$@"; do printf '%s\0' "$__a"; done; }; ` + program
	cmd := exec.Command(bashPath, "-c", script)
	locale := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		locale = "en_US.UTF-8"
	}
	cmd.Env = append(os.Environ(), "LC_ALL="+locale, "LANG="+locale)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("real bash failed for %q: %v (stderr=%q)", program, err, stderr.String())
	}
	raw := stdout.Bytes()
	if len(raw) == 0 {
		return []string{}
	}
	parts := bytes.Split(raw[:len(raw)-1], []byte{0})
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = string(p)
	}
	return out
}
