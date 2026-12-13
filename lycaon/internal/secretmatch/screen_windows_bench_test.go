package secretmatch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func windowFixtureMatcher(tb testing.TB) *Matcher {
	tb.Helper()
	dir := tb.TempDir()
	rule := "id: window-fixture\ntitle: Window fixture\nregex: 'CopperWindow[ \\n]IndigoField'\nseverity: high\nkeywords:\n  - copperwindow\n"
	testutil.FailErr(tb, "write local rule", os.WriteFile(filepath.Join(dir, "window-fixture.yaml"), []byte(rule), 0o600))
	m, err := BuildMatcher(Bundled(), Dir(dir))
	testutil.FailErr(tb, "build matcher", err)
	return m
}

type windowFixture struct {
	input, output string
	spans         []StreamSpan
}

func multiWindowFixture(tb testing.TB, seeded bool) windowFixture {
	tb.Helper()
	const first = "CopperWindow"
	const last = "IndigoField"
	const cut = MaxScreenWindowBytes - 32
	overlapAt := cut - screenWindowOverlapBytes/2
	seamAt := cut - len(first) - 1
	body := []byte(strings.Repeat(".", 2*MaxScreenWindowBytes+screenWindowOverlapBytes+1024))
	// Keep both planted intervals inside the first overlap. Later lines let
	// the second window advance well beyond the seam.
	for i := MaxScreenWindowBytes + 100; i < len(body); i += 8192 {
		body[i] = '\n'
	}
	body[cut-1] = '\n'
	var f windowFixture
	if seeded {
		copy(body[overlapAt:], first+" "+last)
		copy(body[seamAt:], first+"\n"+last)
	}
	f.input = string(body)
	windows := screenWindows(f.input, MaxScreenWindowBytes, screenWindowOverlapBytes)
	if len(windows) < 3 || windows[0].end != cut || windows[1].start > overlapAt ||
		windows[1].start <= windows[0].start || windows[1].end < cut+len(last) {
		tb.Fatalf("fixture missed its overlap or seam: windows=%v", windows)
	}
	if !seeded {
		f.output = f.input
		return f
	}
	var out strings.Builder
	cursor := 0
	for _, span := range [][2]int{{overlapAt, overlapAt + len(first) + 1 + len(last)}, {seamAt, cut - 1}, {cut, cut + len(last)}} {
		start, end := span[0], span[1]
		out.WriteString(f.input[cursor:start])
		before := out.Len()
		out.WriteString(RedactedMarker)
		f.spans = append(f.spans, StreamSpan{InputStart: int64(start), InputEnd: int64(end), OutputStart: int64(before), OutputEnd: int64(out.Len())})
		cursor = end
	}
	out.WriteString(f.input[cursor:])
	f.output = out.String()
	return f
}

func (f windowFixture) bounds() StreamBounds {
	return StreamBounds{InputBytes: int64(len(f.input)), OutputBytes: int64(len(f.output)), MemoryBytes: StreamMemoryBytes, DetectorWork: StreamDetectorWork}
}

type shortWindowReader struct{ io.Reader }

func (r shortWindowReader) Read(p []byte) (int, error) { return r.Reader.Read(p[:min(len(p), 4093)]) }

func TestDefaultStreamWindowsPreserveBytesAndSpans(t *testing.T) {
	m := windowFixtureMatcher(t)
	for _, seeded := range []bool{false, true} {
		f := multiWindowFixture(t, seeded)
		for _, short := range []bool{false, true} {
			var src io.Reader = strings.NewReader(f.input)
			if short {
				src = shortWindowReader{src}
			}
			var out strings.Builder
			var observed []StreamSpan
			got, err := m.ScreenBytes(t.Context(), src, &out, "", StreamPolicy{}, f.bounds(), nil, nil, func(_ context.Context, span StreamSpan) error {
				observed = append(observed, span)
				return nil
			})
			testutil.FailErr(t, "screen default windows", err)
			if got.InputBytes != int64(len(f.input)) || got.OutputBytes != int64(len(f.output)) || got.Redacted != seeded ||
				out.String() != f.output || !slices.Equal(observed, f.spans) {
				t.Fatalf("seeded=%t short=%t result=%+v output matches=%t spans=%v want %v", seeded, short, got, out.String() == f.output, observed, f.spans)
			}
		}
	}
}

func BenchmarkScreenBoundedMultiWindow(b *testing.B) {
	m := windowFixtureMatcher(b)
	for _, tc := range []struct {
		name   string
		seeded bool
	}{{"Clean", false}, {"Seeded", true}} {
		b.Run(tc.name, func(b *testing.B) {
			f := multiWindowFixture(b, tc.seeded)
			b.SetBytes(int64(len(f.input)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, err := m.ScreenBytes(b.Context(), strings.NewReader(f.input), io.Discard, "", StreamPolicy{}, f.bounds(), nil, nil, nil)
				if err != nil {
					testutil.FailErr(b, "screen default windows", err)
				}
			}
		})
	}
}
