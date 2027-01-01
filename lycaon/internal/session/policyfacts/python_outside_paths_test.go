package policyfacts

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func outsideSample(p string) pythonruntime.OutsidePathSample {
	return pythonruntime.OutsidePathSample{Path: p, PathID: sha256.Sum256([]byte(p))}
}

func TestProjectPythonOutsidePathsBoundsAndEscaping(t *testing.T) {
	t.Parallel()

	t.Run("three_distinct_first_seen_order", func(t *testing.T) {
		t.Parallel()
		obs := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: 4,
				Samples: []pythonruntime.OutsidePathSample{
					outsideSample("/etc/passwd"),
					outsideSample("/var/log/app.log"),
					outsideSample("/opt/data.csv"),
				},
			},
			FolderVars: []string{"api", "repo", "scratch"},
		}
		ctx := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
			return name == "cat"
		}))
		got := projectPythonOutsidePaths(ctx, obs)
		if got.attempts != 4 {
			t.Fatalf("attempts = %d, want 4", got.attempts)
		}
		if got.pathsDisplay != `"/etc/passwd", "/var/log/app.log", "/opt/data.csv"` || got.withheld {
			t.Fatalf("pathsDisplay = %q withheld = %v", got.pathsDisplay, got.withheld)
		}
		if got.foldersDisplay != "$api, $repo, $scratch" {
			t.Fatalf("foldersDisplay = %q", got.foldersDisplay)
		}
		if got.readRoute != "command" {
			t.Fatalf("route = %q, want command", got.readRoute)
		}
	})

	t.Run("long_control_and_unicode_within_128_bytes", func(t *testing.T) {
		t.Parallel()
		assertLongControlAndUnicodeWithin128Bytes(t)
	})

	t.Run("nine_short_distinct_shows_omission_while_repeats_do_not", func(t *testing.T) {
		t.Parallel()
		eightShort := make([]pythonruntime.OutsidePathSample, 8)
		for i := range 8 {
			eightShort[i] = outsideSample(fmt.Sprintf("/%c", 'a'+i))
		}
		gotNine, _ := formatPythonOutsidePathsDisplay(eightShort, true)
		if len(gotNine) > maxPythonOutsidePathsDisplayBytes {
			t.Fatalf("nine short display len = %d > %d: %q", len(gotNine), maxPythonOutsidePathsDisplayBytes, gotNine)
		}
		if !strings.HasSuffix(gotNine, ", …") {
			t.Fatalf("nine short distinct names must show omission marker, got %q", gotNine)
		}

		gotRepeats, _ := formatPythonOutsidePathsDisplay(eightShort[:3], false)
		if strings.Contains(gotRepeats, "…") {
			t.Fatalf("3 distinct names repeated 9 times must not show omission marker, got %q", gotRepeats)
		}
	})

	t.Run("withheld_samples_are_reported_not_displayed", func(t *testing.T) {
		t.Parallel()
		withheld := pythonruntime.OutsidePathSample{PathID: sha256.Sum256([]byte("overlong-secret")), Withheld: true}
		got, gotWithheld := formatPythonOutsidePathsDisplay([]pythonruntime.OutsidePathSample{withheld, outsideSample("/etc/hosts")}, false)
		if got != `"/etc/hosts"` || !gotWithheld {
			t.Fatalf("display = %q withheld = %v, want the shown path and withheld", got, gotWithheld)
		}
		got, gotWithheld = formatPythonOutsidePathsDisplay([]pythonruntime.OutsidePathSample{withheld}, false)
		if got != "" || !gotWithheld {
			t.Fatalf("display = %q withheld = %v, want empty and withheld", got, gotWithheld)
		}
	})

	t.Run("no_samples_display_nothing", func(t *testing.T) {
		t.Parallel()
		got, gotWithheld := formatPythonOutsidePathsDisplay(nil, true)
		if got != "" || gotWithheld {
			t.Fatalf("display = %q withheld = %v, want empty", got, gotWithheld)
		}
	})

	t.Run("folders_display_bounds_and_fallback", func(t *testing.T) {
		t.Parallel()
		assertPythonOutsideFoldersDisplay(t)
	})

	t.Run("read_route_selection", func(t *testing.T) {
		t.Parallel()
		assertPythonOutsideReadRouteSelection(t)
	})

	t.Run("looks_are_told_apart_from_refusals", func(t *testing.T) {
		t.Parallel()
		got := projectPythonOutsidePaths(t.Context(), &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{Looked: []pythonruntime.OutsidePathSample{outsideSample("/opt/data.csv")}},
		})
		if got.attempts != 0 || got.pathsDisplay != "" || got.looks != 1 || got.looksDisplay != `"/opt/data.csv"` {
			t.Fatalf("facts = %+v, want one look and no refusal", got)
		}
	})

	t.Run("saturating_attempts_projected_as_int64", func(t *testing.T) {
		t.Parallel()
		obs := &guidance.PythonOutsidePaths{
			Summary: &pythonruntime.OutsidePathSummary{
				Attempts: math.MaxInt32,
				Samples:  []pythonruntime.OutsidePathSample{outsideSample("/etc/hosts")},
			},
		}
		attempts := projectPythonOutsidePaths(context.Background(), obs).attempts
		if attempts != math.MaxInt32 {
			t.Fatalf("attempts = %d, want %d", attempts, math.MaxInt32)
		}
	})
}

func assertLongControlAndUnicodeWithin128Bytes(t *testing.T) {
	t.Helper()
	cases := []struct {
		name    string
		samples []pythonruntime.OutsidePathSample
	}{
		{
			name:    "single_long_ascii",
			samples: []pythonruntime.OutsidePathSample{outsideSample("/" + strings.Repeat("a", 200))},
		},
		{
			name:    "single_control_chars",
			samples: []pythonruntime.OutsidePathSample{outsideSample("/bad\n\r\t\x1b\x00" + strings.Repeat("x", 150))},
		},
		{
			name:    "single_multibyte_unicode",
			samples: []pythonruntime.OutsidePathSample{outsideSample("/" + strings.Repeat("日本語📁", 40))},
		},
		{
			name: "eight_medium_paths",
			samples: func() []pythonruntime.OutsidePathSample {
				out := make([]pythonruntime.OutsidePathSample, 8)
				for i := range 8 {
					out[i] = outsideSample(fmt.Sprintf("/outside/directory/number_%d/file.txt", i))
				}
				return out
			}(),
		},
		{
			name: "two_very_long_paths",
			samples: []pythonruntime.OutsidePathSample{
				outsideSample("/" + strings.Repeat("b", 180)),
				outsideSample("/" + strings.Repeat("c", 180)),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := formatPythonOutsidePathsDisplay(tc.samples, false)
			if len(got) > maxPythonOutsidePathsDisplayBytes {
				t.Fatalf("display len = %d > %d: %q", len(got), maxPythonOutsidePathsDisplayBytes, got)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("display is not valid UTF-8: %q", got)
			}
			if strings.ContainsAny(got, "\n\r\t\x00\x1b") {
				t.Fatalf("display contains unescaped control characters: %q", got)
			}
			if !strings.HasPrefix(got, `"`) {
				t.Fatalf("display must start with quote: %q", got)
			}
			if !strings.Contains(got, "…") {
				t.Fatalf("truncated display must include omission marker: %q", got)
			}
		})
	}
}

func assertPythonOutsideFoldersDisplay(t *testing.T) {
	t.Helper()
	if got := formatPythonFoldersDisplay(nil); got != "" {
		t.Fatalf("empty folders = %q, want empty", got)
	}
	var many []string
	for i := range 20 {
		many = append(many, fmt.Sprintf("folder_%02d", i))
	}
	got := formatPythonFoldersDisplay(many)
	if len(got) > maxPythonFoldersDisplayBytes {
		t.Fatalf("folders display len = %d > %d: %q", len(got), maxPythonFoldersDisplayBytes, got)
	}
	if !utf8.ValidString(got) || !strings.HasPrefix(got, "$folder_00") || !strings.HasSuffix(got, ", …") {
		t.Fatalf("unexpected bounded folders display: %q", got)
	}
}

func assertPythonOutsideReadRouteSelection(t *testing.T) {
	t.Helper()
	cmdWithCat := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"command", "read"}).WithPrograms(func(name string) bool {
		return name == "cat"
	}))
	if got := pythonOutsideReadRoute(cmdWithCat); got != oar.PythonOutsideReadRouteCommand {
		t.Fatalf("command+cat route = %q, want %q", got, oar.PythonOutsideReadRouteCommand)
	}

	cmdWithoutCat := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"command", "read"}).WithPrograms(func(name string) bool {
		return name == "python3"
	}))
	if got := pythonOutsideReadRoute(cmdWithoutCat); got != oar.PythonOutsideReadRouteRead {
		t.Fatalf("command without cat + read route = %q, want %q", got, oar.PythonOutsideReadRouteRead)
	}

	readOnly := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"read"}))
	if got := pythonOutsideReadRoute(readOnly); got != oar.PythonOutsideReadRouteRead {
		t.Fatalf("read route = %q, want %q", got, oar.PythonOutsideReadRouteRead)
	}

	attachOnly := toolreach.WithRequest(context.Background(), toolreach.Offered([]string{"python"}))
	if got := pythonOutsideReadRoute(attachOnly); got != oar.PythonOutsideReadRouteAttach {
		t.Fatalf("attach route = %q, want %q", got, oar.PythonOutsideReadRouteAttach)
	}
}
