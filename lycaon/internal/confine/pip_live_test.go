package confine_test

import (
	"archive/zip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// pip in a virtual environment inside the project installs and upgrades
// packages while the project's protected names are closed. It needs the public
// certificate list it carries, and here it also replaces another copy of it.
func TestPipWorksWhileProtectedNamesAreClosed(t *testing.T) {
	helper := requireLiveBoundary(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	catalog, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load protected names", err)
	workspace, c := restoredWorkspaceFixture(t, restoredWorkspace{"project", func(control string) (string, confine.Confinement) {
		workspace := filepath.Join(filepath.Dir(control), "project")
		return workspace, workspaceConfinement(workspace)
	}})
	index, environment := filepath.Join(workspace, "index"), filepath.Join(workspace, ".venv")
	testutil.FailErr(t, "create package index", os.MkdirAll(index, 0o700))
	writeWheel(t, index, "demo", "1.0", map[string]string{"demo/__init__.py": ""})
	for _, version := range []string{"1.0", "2.0"} {
		writeWheel(t, index, "certifi", version, map[string]string{"certifi/__init__.py": "", "certifi/cacert.pem": "public " + version})
	}
	if out, err := exec.Command(python, "-m", "venv", environment).CombinedOutput(); err != nil { // #nosec G204 -- the installed interpreter
		t.Skipf("this Python cannot create a virtual environment: %s", out)
	}
	secret := filepath.Join(workspace, ".env")
	writeFixtureFile(t, secret)

	pip := func(public []string, args ...string) (int, string) {
		c.ReadDenyNames = confine.ReadDenyNames{Below: []string{workspace}, Names: catalog.ProtectedNames(sensitivepath.ModeRead), Public: public}
		args = append([]string{"-m", "pip", "--disable-pip-version-check", "--no-cache-dir", "install", "--no-index", "--find-links", index}, args...)
		return confinedRun(t, helper, c, filepath.Join(environment, "bin", "python"), args...)
	}
	code, out := pip(nil, "demo")
	t.Logf("with the public list closed: exit %d: %s", code, out)
	for _, args := range [][]string{{"--force-reinstall", "demo"}, {"certifi==1.0"}, {"--upgrade", "certifi"}} {
		if code, out := pip(catalog.PublicFiles(), args...); code != 0 {
			t.Errorf("pip install %s: exit %d: %s", strings.Join(args, " "), code, out)
		} else {
			t.Logf("pip install %s: %s", strings.Join(args, " "), out)
		}
	}
	// pip renames the old copy before deleting it, which can leave its folder
	// behind. An ordinary command, without the package boundary, removes it.
	leftovers, err := filepath.Glob(filepath.Join(environment, "lib", "python*", "site-packages", "~*"))
	testutil.FailErr(t, "find leftover folders", err)
	t.Logf("folders left by the upgrade: %q", leftovers)
	ordinary := c
	ordinary.ReadDenyNames = confine.ReadDenyNames{}
	for _, leftover := range leftovers {
		if code, out := confinedRun(t, helper, ordinary, "/bin/rm", "-r", "--", leftover); code != 0 {
			t.Errorf("an ordinary command cannot remove %s: exit %d: %s", leftover, code, out)
		}
	}
	if _, out := confinedRun(t, helper, c, "/bin/sh", "-c", `cat "$1"; exit 0`, "sh", secret); strings.Contains(out, "fixture") {
		t.Errorf("the project's secret file is open: %s", out)
	}
}

func writeWheel(t *testing.T, folder, name, version string, files map[string]string) {
	t.Helper()
	info := fmt.Sprintf("%s-%s.dist-info/", name, version)
	files[info+"METADATA"] = fmt.Sprintf("Metadata-Version: 2.1\nName: %s\nVersion: %s\n", name, version)
	files[info+"WHEEL"] = "Wheel-Version: 1.0\nGenerator: fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n"
	record := info + "RECORD,,\n"
	for path := range files {
		record += path + ",,\n"
	}
	files[info+"RECORD"] = record
	file, err := os.Create(filepath.Join(folder, fmt.Sprintf("%s-%s-py3-none-any.whl", name, version)))
	testutil.FailErr(t, "create wheel", err)
	archive := zip.NewWriter(file)
	for path, text := range files {
		entry, err := archive.Create(path)
		testutil.FailErr(t, "add "+path, err)
		_, err = entry.Write([]byte(text))
		testutil.FailErr(t, "write "+path, err)
	}
	testutil.FailErr(t, "finish wheel", archive.Close())
	testutil.FailErr(t, "close wheel", file.Close())
}
