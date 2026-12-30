package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestChmodToolSymbolicPlusX(t *testing.T) {
	tmpDir := t.TempDir()
	script := filepath.Join(tmpDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o644); err != nil {
		testutil.FailErr(t, "write script", err)
	}
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Chmod(context.Background(), []string{"run.sh"}, "+x", nativefixture.Context(tmpDir))
	testutil.FailErr(t, "chmod +x", err)
	if len(out) != 1 || out[0].ModeBefore != "644" || out[0].ModeAfter != "755" {
		t.Fatalf("chmod = %+v", out)
	}
	info, err := os.Stat(script)
	testutil.FailErr(t, "stat script", err)
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode after +x = %o, want 755", info.Mode().Perm())
	}
}

func TestChmodToolOctal755(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "bin"), []byte("x"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Chmod(context.Background(), []string{"bin"}, "755", nativefixture.Context(tmpDir))
	testutil.FailErr(t, "chmod 755", err)
	if len(out) != 1 || out[0].ModeAfter != "755" {
		t.Fatalf("chmod = %+v", out)
	}
}

func TestChmodToolRejects777(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Chmod(context.Background(), []string{"a.txt"}, "777", nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ChmodModeDenied {
		t.Fatalf("err = %v want CHMOD_MODE_DENIED", err)
	}
	info, err := os.Stat(filepath.Join(tmpDir, "a.txt"))
	testutil.FailErr(t, "stat refused file", err)
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("refused chmod changed mode to %v", info.Mode().Perm())
	}
}

func TestChmodToolRejectsSetuidOctal(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "a.txt"), []byte("a"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	for _, mode := range []string{"4755", "u+s", "+t"} {
		_, err := tool.Chmod(context.Background(), []string{"a.txt"}, mode, nativefixture.Context(tmpDir))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.ChmodSpecialBitDenied {
			t.Fatalf("mode %s: err = %v want CHMOD_SPECIAL_BIT_DENIED", mode, err)
		}
	}
}

func TestChmodToolRejectsGitPath(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDir, ".git"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir .git", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "config"), []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write config", err)
	}
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Chmod(context.Background(), []string{".git/config"}, "+x", nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied {
		t.Fatalf("err = %v want GIT_INTERNALS_WRITE_DENIED", err)
	}
}

func TestChmodToolRejectsNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Chmod(context.Background(), []string{"missing.sh"}, "+x", nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ChmodNotFound {
		t.Fatalf("err = %v want CHMOD_NOT_FOUND", err)
	}
}

func TestDeleteToolRemovesFile(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "stale.go"), []byte("package x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"stale.go"}}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "delete file", err)
	if len(out.Deleted) != 1 || out.Deleted[0] != "stale.go" {
		t.Fatalf("delete = %+v", out)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "stale.go")); !os.IsNotExist(err) {
		t.Fatal("file should be removed")
	}
}

func TestDeleteToolRemovesEmptyDir(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, "empty"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	out, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"empty"}}, nativefixture.Context(tmpDir))
	testutil.FailErr(t, "delete dir", err)
	if len(out.Deleted) != 1 || out.Deleted[0] != "empty" {
		t.Fatalf("delete = %+v", out)
	}
}

func TestDeleteToolFilesOnlyRejectsEmptyDir(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmpDir, "empty"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"empty"}, FilesOnly: true}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DeleteIsDirectory {
		t.Fatalf("err = %v want DELETE_IS_DIRECTORY", err)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "empty")); statErr != nil {
		t.Fatalf("files_only removed the directory: %v", statErr)
	}
}

func TestDeleteToolRejectsNonEmptyDir(t *testing.T) {
	tmpDir := t.TempDir()
	dir := filepath.Join(tmpDir, "pkg")
	if err := os.Mkdir(dir, 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	for i := range 257 {
		testutil.FailErr(t, "write child", os.WriteFile(filepath.Join(dir, fmt.Sprintf("keep-%03d.go", i)), []byte("x"), 0o644))
	}
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"pkg"}}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DeleteNotEmpty {
		t.Fatalf("err = %v want DELETE_NOT_EMPTY", err)
	}
	if reject.Data["entries"] != 257 {
		t.Fatalf("directory count = %v, want 257 across multiple pages", reject.Data["entries"])
	}
	remaining, err := os.ReadDir(dir)
	testutil.FailErr(t, "read rejected directory", err)
	if len(remaining) != 257 {
		t.Fatalf("rejected deletion changed children: %d", len(remaining))
	}
}

func TestDeleteChildCountKeepsRootAndReleasesMemory(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed outside directory", os.WriteFile(filepath.Join(outside, "private"), []byte("fixture"), 0o600))
	testutil.FailErr(t, "replace directory with escaping alias", os.Symlink(outside, filepath.Join(root, "alias")))
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "operation memory", err)
	count, err := countMutationChildren(t.Context(), fseffect.Location{Root: root, Rel: "alias"}, memory)
	if !errors.Is(err, fseffect.ErrSymlink) || count != 0 {
		t.Fatalf("escaping count=%d err=%v", count, err)
	}
	if used := memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("failed count retained memory: %+v", used)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = countMutationChildren(ctx, fseffect.Location{Root: root, Rel: "."}, memory)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled count error=%v", err)
	}
	if used := memory.InUse(); used != (toolcontract.ProgramMemoryUsage{}) {
		t.Fatalf("canceled count retained memory: %+v", used)
	}
}

func TestDeleteToolRejectsNotFound(t *testing.T) {
	tmpDir := t.TempDir()
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"missing.go"}}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DeleteNotFound {
		t.Fatalf("err = %v want DELETE_NOT_FOUND", err)
	}
}

func TestDeleteToolRejectsGitPath(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmpDir, ".git"), 0o755); err != nil {
		testutil.FailErr(t, "mkdir .git", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		testutil.FailErr(t, "write HEAD", err)
	}
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{".git/HEAD"}}, nativefixture.Context(tmpDir))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.GitInternalsWriteDenied || reject.Data["class"] != "metadata" {
		t.Fatalf("err = %v want GIT_INTERNALS_WRITE_DENIED for repository metadata", err)
	}
	head, err := os.ReadFile(filepath.Join(tmpDir, ".git", "HEAD"))
	testutil.FailErr(t, "read refused HEAD", err)
	if string(head) != "ref: refs/heads/main\n" {
		t.Fatalf("refused delete changed HEAD to %q", head)
	}
}

func TestDeleteToolRejectsPathOutsideRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	testutil.FailErr(t, "mkdir root", os.Mkdir(root, 0o755))
	outside := filepath.Join(parent, "outside.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outside, []byte("outside"), 0o644))
	tool := &DeleteTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Delete(context.Background(), DeleteInput{Paths: []string{"../outside.txt"}}, nativefixture.Context(root))
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.DeletePathDenied {
		t.Fatalf("err = %v want DELETE_PATH_DENIED", err)
	}
	data, err := os.ReadFile(outside)
	testutil.FailErr(t, "read outside file", err)
	if string(data) != "outside" {
		t.Fatalf("refused delete changed the outside file: %q", data)
	}
}

func TestChmodRecoveryModesMatchAcceptedPermissions(t *testing.T) {
	reject := toolrejection.AsToolReject(chmodModeRejection(&permissionModeDenial{mode: "777"}))
	modes, ok := reject.Data["chmod_allowed_modes"].([]string)
	if !ok || len(modes) == 0 {
		t.Fatalf("missing recoverable modes: %+v", reject.Data)
	}
	offered := map[os.FileMode]bool{}
	for _, mode := range modes {
		resolved, err := resolvePermissionMode(0o600, mode)
		testutil.FailErr(t, "resolve advertised mode", err)
		offered[resolved] = true
	}
	for mode := os.FileMode(0); mode <= 0o777; mode++ {
		err := validatePermissionMode(mode)
		if (err == nil) != offered[mode] {
			t.Fatalf("mode %o: accepted=%v advertised=%v", mode, err == nil, offered[mode])
		}
	}
}

func TestOctalPermissionParsingRejectsPartialInput(t *testing.T) {
	for _, spec := range []string{"755x", "00755", "755\n", "755 ", "x755", "1755", "4755", "8755", "7559", "0755junk"} {
		if _, err := parseOctalPermissionMode(spec); err == nil {
			t.Errorf("accepted malformed or special mode %q", spec)
		}
	}
	for _, spec := range []string{"755", "0755", "644", "0644"} {
		_, err := parseOctalPermissionMode(spec)
		testutil.FailErr(t, "parse complete octal mode", err)
	}
}

// A hard-linked file's metadata is shared with names outside review, so chmod
// refuses it and leaves every name's mode unchanged.
func TestChmodToolRefusesHardLinkedFile(t *testing.T) {
	project, elsewhere := t.TempDir(), t.TempDir()
	other := filepath.Join(elsewhere, "shared.txt")
	testutil.FailErr(t, "write file", os.WriteFile(other, []byte("x"), 0o644))
	testutil.FailErr(t, "hard link", os.Link(other, filepath.Join(project, "linked.txt")))
	tool := &ChmodTool{Boundary: nativefixture.Boundary(t)}
	_, err := tool.Chmod(context.Background(), []string{"linked.txt"}, "600", nativefixture.Context(project))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.MetadataTargetHardLinked {
		t.Fatalf("chmod of a hard-linked file = %v", err)
	}
	info, err := os.Stat(other)
	testutil.FailErr(t, "stat other name", err)
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("other name's mode = %v", info.Mode().Perm())
	}
}
