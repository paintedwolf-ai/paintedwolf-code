package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
)

func TestPathPatternCoversSlashBeforeClean(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name    string
		pattern string
		target  string
		want    bool
	}{
		{name: "bare name matches root file", pattern: "Makefile", target: "Makefile", want: true},
		{name: "bare name matches nested file", pattern: "Makefile", target: "sub/Makefile", want: true},
		{name: "bare name matches absolute nested file", pattern: "Makefile", target: filepath.Join(root, "sub", "Makefile"), want: true},
		{name: "dot-slash matches root file", pattern: "./Makefile", target: "Makefile", want: true},
		{name: "dot-slash matches absolute root file", pattern: "./Makefile", target: filepath.Join(root, "Makefile"), want: true},
		{name: "dot-slash does not match nested file", pattern: "./Makefile", target: "sub/Makefile", want: false},
		{name: "dot-slash does not match absolute nested file", pattern: "./Makefile", target: filepath.Join(root, "sub", "Makefile"), want: false},
		{name: "star covers nested file", pattern: "*", target: "sub/a.go", want: true},
		{name: "empty pattern covers nothing", pattern: "", target: "Makefile", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := settings.PathPatternCovers(root, tc.pattern, tc.target); got != tc.want {
				t.Fatalf("PathPatternCovers(%q, %q, %q) = %v, want %v", root, tc.pattern, tc.target, got, tc.want)
			}
		})
	}
}
