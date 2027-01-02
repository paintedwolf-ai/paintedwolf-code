package library_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fatih/semgroup"
	"github.com/zricethezav/gitleaks/v8/sources"

	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The secret engine goes on past a file or folder it cannot read; the scan
// names it and keeps what the other files hold.
func TestSecretScanNamesWhatItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	project := t.TempDir()
	var files []string
	for name, body := range map[string]string{
		"open/keys.env":   "AWS_ACCESS_KEY_ID=AKIAQYJK5TXV4NZR7SGB\n",
		"open/locked.env": "token\n",
		"shut/inner.env":  "token\n",
	} {
		path := filepath.Join(project, filepath.FromSlash(name))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
		files = append(files, path)
	}
	for _, locked := range []string{"open/locked.env", "shut"} {
		path := filepath.Join(project, filepath.FromSlash(locked))
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat "+locked, err)
		testutil.FailErr(t, "lock "+locked, os.Chmod(path, 0))
		t.Cleanup(func() { _ = os.Chmod(path, info.Mode()) })
	}
	for name, tc := range map[string]struct{ targets, want, read []string }{
		"whole folder": {nil, []string{"open/locked.env", "shut"}, nil},
		"named files":  {files, []string{"open/locked.env", "shut/inner.env"}, []string{"open/keys.env"}},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := newGitleaksScanner(t).Run(t.Context(), scan.ScanRequest{ProjectDir: project, Paths: tc.targets})
			testutil.FailErr(t, "scan", err)
			scanoutput.NormalizeResultPaths(result, project)
			if len(result.Findings) != 1 {
				t.Errorf("findings of the readable file = %+v", result.Findings)
			}
			var unread []string
			for _, gap := range result.Warnings {
				if gap.Kind != api.ScanWarningTargetUnscanned || gap.Message == "" {
					t.Errorf("gap = %+v", gap)
				}
				unread = append(unread, gap.File)
			}
			if !slices.Equal(unread, tc.want) {
				t.Errorf("unread = %v, want %v", unread, tc.want)
			}
			if read := slices.Collect(maps.Keys(result.ReadFiles())); !slices.Equal(read, tc.read) {
				t.Errorf("read files = %v, want %v", read, tc.read)
			}
		})
	}
}

// A file whose time ends while it is being read must not pass for a read one.
func TestSecretFilesReportAContextThatEndsInsideTheLastFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.env")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("token\n"), 0o600))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	files := &sources.Files{Path: path, Sema: semgroup.NewGroup(t.Context(), 1)}
	err := files.Fragments(ctx, func(sources.Fragment, error) error {
		stop()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the context's", err)
	}
}
