package textutil

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Every utility that opens the files its operands name declares them through
// PrepareNative with preserved field identity, so admission reviews each read
// and write before the utility runs.
func TestFileOperandsAreDeclaredTargets(t *testing.T) {
	h := newHarness(t)
	h.seed("a.csv", "k1,v1\nk2,v2\n")
	h.seed("b.csv", "k3,v3\n")
	h.seed("table.txt", "a b\nc d\n")
	h.seed("long.txt", "1234567890123456789012345\n")
	h.seed("lines.txt", "abc\ndef\n")
	h.seed("in.txt", "a\na\nb\n")
	h.seed("raw.txt", "b\na\n")
	h.seed("p1.txt", "1 a\n2 b\n")
	h.seed("p2.txt", "1 x\n2 y\n")
	h.seed("prog.awk", "{print $1}\n")
	h.seed("extra.txt", "EXTRA\n")
	h.seed("unreached.txt", "NEVER\n")
	h.seed("edit.txt", "a\nb\n")
	h.seed("script.sed", "1r extra.txt\nw sed-file-out.txt\n")
	h.seed("cond.sed", "w sed-cond-out.txt\nQ\nr unreached.txt\n")

	frame, err := projectpaths.NewProgramPaths(t.Context(), h.owners.Revisions.Boundary, h.tc, "")
	testutil.FailErr(t, "program paths", err)

	cases := []fileOperandCase{
		{
			name:        "cut",
			source:      "cut -d , -f 1 a.csv b.csv",
			wantTargets: []commandprogram.PathTarget{{Path: "a.csv"}, {Path: "b.csv"}},
		},
		{
			name:        "column",
			source:      "column -t table.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "table.txt"}},
		},
		{
			name:        "fold",
			source:      "fold -w 20 long.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "long.txt"}},
		},
		{
			name:        "rev",
			source:      "rev lines.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "lines.txt"}},
		},
		{
			name:        "iconv",
			source:      "iconv -f latin1 -t utf-8 -o iconv-out.txt in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "iconv-out.txt", Write: true}, {Path: "in.txt"}},
			wantWrites:  map[string]string{"iconv-out.txt": "a\na\nb\n"},
		},
		{
			name:        "awk inline",
			source:      "awk '{print}' in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "in.txt"}},
		},
		{
			name:        "awk script file",
			source:      "awk -f prog.awk in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "prog.awk"}, {Path: "in.txt"}},
		},
		{
			name:        "sort -o",
			source:      "sort -o sorted.txt raw.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "sorted.txt", Write: true}, {Path: "raw.txt"}},
			wantWrites:  map[string]string{"sorted.txt": "a\nb\n"},
		},
		{
			name:        "uniq read only",
			source:      "uniq in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "in.txt"}},
		},
		{
			name:        "uniq output operand",
			source:      "uniq in.txt uniq-out.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "in.txt"}, {Path: "uniq-out.txt", Write: true}},
			wantWrites:  map[string]string{"uniq-out.txt": "a\nb\n"},
		},
		{
			name:        "paste",
			source:      "paste p1.txt p2.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "p1.txt"}, {Path: "p2.txt"}},
		},
		{
			name:        "join",
			source:      "join p1.txt p2.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "p1.txt"}, {Path: "p2.txt"}},
		},
		{
			name:        "comm",
			source:      "comm p1.txt p2.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "p1.txt"}, {Path: "p2.txt"}},
		},
		{
			name:        "tac",
			source:      "tac a.csv b.csv",
			wantTargets: []commandprogram.PathTarget{{Path: "a.csv"}, {Path: "b.csv"}},
		},
		{
			name:        "sed inline r and w",
			source:      "sed '1r extra.txt\nw sed-inline-out.txt' in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "extra.txt"}, {Path: "sed-inline-out.txt", Write: true}, {Path: "in.txt"}},
			wantWrites:  map[string]string{"sed-inline-out.txt": "a\na\nb\n"},
		},
		{
			name:        "sed in-place with backup",
			source:      "sed -i.bak 's/a/A/' edit.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "edit.txt", Write: true}, {Path: "edit.txt.bak", Write: true}},
			wantWrites:  map[string]string{"edit.txt": "A\nb\n", "edit.txt.bak": "a\nb\n"},
		},
		{
			name:        "sed -f reached r and w",
			source:      "sed -f script.sed in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "script.sed"}, {Path: "extra.txt"}, {Path: "sed-file-out.txt", Write: true}, {Path: "in.txt"}},
			wantWrites:  map[string]string{"sed-file-out.txt": "a\na\nb\n"},
		},
		{
			name:        "sed -f conditional unreached r",
			source:      "sed -f cond.sed in.txt",
			wantTargets: []commandprogram.PathTarget{{Path: "cond.sed"}, {Path: "unreached.txt"}, {Path: "sed-cond-out.txt", Write: true}, {Path: "in.txt"}},
			unreached:   []string{"unreached.txt"},
			wantWrites:  map[string]string{"sed-cond-out.txt": "a\n"},
		},
	}

	covered := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			covered[assertOperandsDeclared(t, h, frame, tc)] = true
		})
	}
	for name := range fileUtilities {
		if !covered[name] {
			t.Errorf("file utility %q was not exercised", name)
		}
	}

	t.Run("unresolved database namespace and process substitution flags", func(t *testing.T) { assertUnresolvedOperands(t, h, frame) })
}

type fileOperandCase struct {
	name        string
	source      string
	wantTargets []commandprogram.PathTarget
	unreached   []string
	wantWrites  map[string]string
}

// assertOperandsDeclared runs one utility: every file it reads or writes was declared before.
// It returns the operation that ran.
func assertOperandsDeclared(t *testing.T, h *harness, frame *projectpaths.ProgramPaths, tc fileOperandCase) string {
	t.Helper()
	request, release := h.bind(tc.source)
	defer release()
	prepared, err := h.owners.PrepareNative(t.Context(), frame, h.ports(), request)
	testutil.FailErr(t, tc.source+" PrepareNative", err)
	if !slices.Equal(prepared.Review.PathTargets, tc.wantTargets) {
		prepared.Close()
		t.Fatalf("%s: targets %+v, want %+v", tc.source, prepared.Review.PathTargets, tc.wantTargets)
	}

	var stdout, stderr bytes.Buffer
	result, err := prepared.InvokeOwner(t.Context(), h.ports(), commandprogram.Streams{
		Input:  io.NopCloser(strings.NewReader("")),
		Output: &stdout,
		Error:  &stderr,
	})
	testutil.FailErr(t, tc.source+" InvokeOwner", err)
	if result.Status != 0 {
		t.Fatalf("%s: status=%d stderr=%q", tc.source, result.Status, stderr.String())
	}

	declared := map[string]bool{}
	declaredWrite := map[string]bool{}
	for _, target := range prepared.Review.PathTargets {
		declared[target.Path] = true
		if target.Write {
			declaredWrite[target.Path] = true
		}
	}
	sourcePins := map[string]bool{}
	destPins := map[string]bool{}
	for _, pin := range h.pins.executions[request.Invocation.Identity.ExecutionID] {
		switch pin.Role {
		case toolcontract.SourceRevision:
			sourcePins[pin.Path] = true
			if !declared[pin.Path] {
				t.Errorf("%s: undeclared source pin %q", tc.source, pin.Path)
			}
		case toolcontract.DestinationRevision:
			destPins[pin.Path] = true
			if !declaredWrite[pin.Path] {
				t.Errorf("%s: undeclared write pin %q", tc.source, pin.Path)
			}
		}
	}
	unreachedSet := map[string]bool{}
	for _, path := range tc.unreached {
		unreachedSet[path] = true
		if sourcePins[path] {
			t.Errorf("%s: conditional unreached read %q was pinned", tc.source, path)
		}
	}
	for _, target := range prepared.Review.PathTargets {
		if !target.Write && !unreachedSet[target.Path] && !sourcePins[target.Path] {
			t.Errorf("%s: declared read %q was not pinned (pins=%v)", tc.source, target.Path, sourcePins)
		}
	}
	for path, wantBody := range tc.wantWrites {
		if !declaredWrite[path] {
			t.Errorf("%s: written file %q was not declared as write target", tc.source, path)
		}
		if !destPins[path] {
			t.Errorf("%s: written file %q lacked destination pin", tc.source, path)
		}
		data, err := os.ReadFile(filepath.Join(h.root, path))
		testutil.FailErr(t, tc.source+" read "+path, err)
		if string(data) != wantBody {
			t.Errorf("%s: %s = %q, want %q", tc.source, path, string(data), wantBody)
		}
	}
	return request.OperationID
}

// assertUnresolvedOperands covers operands that name no project file.
func assertUnresolvedOperands(t *testing.T, h *harness, frame *projectpaths.ProgramPaths) {
	t.Helper()
	request, release := h.bind(`uniq "$db/in.txt" "$db/out.txt"`)
	defer release()
	prepared, err := h.owners.PrepareNative(t.Context(), frame, h.ports(), request)
	testutil.FailErr(t, "uniq unresolved", err)
	defer prepared.Close()
	wantUnresolved := []commandprogram.PathTarget{
		{Path: "/in.txt", Write: false, Unresolved: true},
		{Path: "/out.txt", Write: true, Unresolved: true},
	}
	if !slices.Equal(prepared.Review.PathTargets, wantUnresolved) {
		t.Fatalf("uniq unresolved targets = %+v, want %+v", prepared.Review.PathTargets, wantUnresolved)
	}

	sedReq, sedRelease := h.bind(`sed -f "$db/script.sed" in.txt`)
	defer sedRelease()
	if _, err := h.owners.PrepareNative(t.Context(), frame, h.ports(), sedReq); toolrejection.AsToolReject(err) == nil {
		t.Fatalf("sed -f unresolved should be refused, got err=%v", err)
	}

	inSub := commandprogram.Field{
		Value:        "/dev/fd/63",
		Substitution: commandprogram.NewProcessSubstitution("/dev/fd/63", "<(", nil, nil),
	}
	outSub := commandprogram.Field{
		Value:        "/dev/fd/62",
		Substitution: commandprogram.NewProcessSubstitution("/dev/fd/62", ">(", nil, nil),
	}
	for _, tc := range []struct {
		name   string
		source string
		patch  func(commandprogram.Fields)
		want   []commandprogram.PathTarget
	}{
		{
			name:   "paste omits input process substitution",
			source: "paste /dev/fd/63 p1.txt",
			patch:  func(argv commandprogram.Fields) { argv[1] = inSub },
			want:   []commandprogram.PathTarget{{Path: "p1.txt"}},
		},
		{
			name:   "uniq omits input process substitution and keeps write operand",
			source: "uniq /dev/fd/63 uniq-sub-out.txt",
			patch:  func(argv commandprogram.Fields) { argv[1] = inSub },
			want:   []commandprogram.PathTarget{{Path: "uniq-sub-out.txt", Write: true}},
		},
		{
			name:   "uniq retains write process substitution",
			source: "uniq in.txt /dev/fd/62",
			patch:  func(argv commandprogram.Fields) { argv[2] = outSub },
			want:   []commandprogram.PathTarget{{Path: "in.txt"}, {Path: "/dev/fd/62", Write: true}},
		},
		{
			name:   "sort -o retains write process substitution",
			source: "sort -o /dev/fd/62 raw.txt",
			patch:  func(argv commandprogram.Fields) { argv[2] = outSub },
			want:   []commandprogram.PathTarget{{Path: "/dev/fd/62", Write: true}, {Path: "raw.txt"}},
		},
		{
			name:   "uniq omits stdin dash and keeps write operand",
			source: "uniq - uniq-stdin-out.txt",
			want:   []commandprogram.PathTarget{{Path: "uniq-stdin-out.txt", Write: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, rel := h.bind(tc.source)
			defer rel()
			if tc.patch != nil {
				tc.patch(req.Argv)
			}
			prep, err := h.owners.PrepareNative(t.Context(), frame, h.ports(), req)
			testutil.FailErr(t, tc.name, err)
			defer prep.Close()
			if !slices.Equal(prep.Review.PathTargets, tc.want) {
				t.Fatalf("%s: targets = %+v, want %+v", tc.name, prep.Review.PathTargets, tc.want)
			}
		})
	}
}
