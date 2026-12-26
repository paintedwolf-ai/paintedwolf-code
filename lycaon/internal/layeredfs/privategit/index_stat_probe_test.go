package privategit

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestPrivateIndexComparison(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprint(split), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			aged := time.Unix(1700000000, 250000000)
			write := func(name, text string) {
				t.Helper()
				p := filepath.Join(src, name)
				testutil.FailErr(t, "write", os.WriteFile(p, []byte(text), 0o644))
				testutil.FailErr(t, "set time", os.Chtimes(p, aged, aged))
			}
			names := []string{"clean", "changed", "deleted", "type", "skip", "assume", "conflict", "odd\nname"}
			for _, name := range names {
				write(name, "base")
			}
			gittest.InitCommit(t, src, "initial")
			git := func(args ...string) string { return gittest.Run(t, src, args...) }
			git("update-index", "--assume-unchanged", "assume")
			git("update-index", "--skip-worktree", "skip")
			write("intent", "data")
			git("add", "-N", "intent")
			id := strings.TrimSpace(git("rev-parse", "HEAD:conflict"))
			git("update-index", "--force-remove", "conflict")
			conflict := fmt.Sprintf("100644 %s 1\tconflict\n100644 %s 2\tconflict\n100644 %s 3\tconflict\n", id, id, id)
			run := func(dir string, opts gitexec.Opts, args ...string) []byte {
				t.Helper()
				out, code, err := gitexec.Run(t.Context(), dir, args, opts)
				if err != nil || code != 0 {
					t.Fatalf("%q: code %d err %v out %q", args, code, err, out)
				}
				return out
			}
			run(src, gitexec.Opts{Profile: gitexec.ProfileHermetic, Input: []byte(conflict)}, "update-index", "--index-info")
			if split {
				git("update-index", "--split-index")
			}
			for _, name := range []string{"changed", "skip", "assume", "odd\nname", "conflict"} {
				write(name, "edit")
			}
			testutil.FailErr(t, "delete", os.Remove(filepath.Join(src, "deleted")))
			testutil.FailErr(t, "replace", os.Remove(filepath.Join(src, "type")))
			testutil.FailErr(t, "symlink", os.Symlink("clean", filepath.Join(src, "type")))
			gittest.Init(t, dst)
			stage, source := filepath.Join(dst, ".git"), filepath.Join(src, ".git")
			open := func(dir string) *os.Root {
				t.Helper()
				r, err := os.OpenRoot(dir)
				testutil.FailErr(t, "open", err)
				t.Cleanup(func() { _ = r.Close() })
				return r
			}
			_, err := stageCapturedIndex(open(source), open(stage), source, true)
			testutil.FailErr(t, "copy index", err)
			testutil.FailErr(t, "write alternates", os.WriteFile(filepath.Join(stage,"objects","info","alternates"), []byte(filepath.Join(source,"objects")+"\n"), 0o600))
			testutil.FailErr(t, "private config", os.WriteFile(filepath.Join(stage,"config"), []byte(privateGitBaseConfig), 0o600))
			info := func(name string) time.Time {
				t.Helper()
				stat, err := os.Stat(name)
				testutil.FailErr(t, "stat", err)
				return stat.ModTime()
			}
			signature := func() string {
				t.Helper()
				files, err := SharedIndexNames(source)
				testutil.FailErr(t, "list shared indexes", err)
				slices.Sort(files)
				var out string
				for _, name := range append(files,"index") {
					path := filepath.Join(source, name)
					raw, err := os.ReadFile(path)
					testutil.FailErr(t, "read index", err)
					out += fmt.Sprint(name,info(path),sha256HexBytes(raw))
				}
				return out
			}
			initial := signature()
			index := filepath.Join(stage,"index")
			stamp := info(index)
			args := []string{"--git-dir="+stage,"--work-tree="+src}
			opts := gitexec.Opts{Profile: gitexec.ProfileHermetic,Offline:true,IndexFile:index}
			diff := func(o gitexec.Opts) []byte {
				return run(dst, o, append(args,"diff-files","--raw","-z","--no-abbrev","--ignore-submodules=all","--no-ext-diff","--no-textconv","--")...)
			}
			t.Logf("minimal %q", diff(opts))
			full := opts
			full.ExtraConfig = []string{"core.checkStat=default","core.trustctime=true"}
			raw := diff(full)
			t.Logf("full %q", raw)
			list := func() []byte { return run(dst, opts, append(args,"ls-files","-s","-v","-z")...) }
			before := list()
			t.Logf("entries %q",before)
			opts.Input = fmt.Appendf(nil,"100644 %s\tchanged%c100644 %s\todd\nname%c100644 %s\ttype%c",id,0,id,0,id,0)
			run(dst,opts,append(args,"update-index","-z","--index-info")...)
			opts.Input = nil
			testutil.FailErr(t, "restore time", os.Chtimes(index,stamp,stamp))
			after := diff(opts)
			t.Logf("marked %q", after)
			if !bytes.Equal(before,list()) || signature()!=initial || !info(index).Equal(stamp) {
				t.Errorf("original metadata, private entries or index time changed")
			}
			if !bytes.Contains(after,[]byte("\x00changed\x00")) || !bytes.Contains(after,[]byte("\x00odd\nname\x00")) {
				t.Errorf("changed names missing")
			}
		})
	}
}
