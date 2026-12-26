package toolhost

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Every byte (including ones that are not UTF-8) and representative Unicode
// classes must reach the guest as exactly os.path.join(folder, rel). The
// expected value travels as hex, independent of the rendered literal.
func TestSessionPathExpressionsNameTheirFileInPortablePython(t *testing.T) {
	image, imgErr := portablepython.DiscoverImageDir()
	if imgErr != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable (set PW_REQUIRE_NATIVE_QUAL=1 to require)")
	}
	testutil.FailErr(t, "discover Python runtime", imgErr)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(context.WithoutCancel(t.Context()))) })

	f := programtest.New(t, programtest.Options{})
	runner := &portablePythonRunner{boundary: f.Boundary}
	services := CommandServices{pythonRunner: runner, commandTool: &command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}}
	services.SetPortablePython(svc)
	services.setProgramExecutor(f.Runtime.Executor)
	f.Runtime.PortablePython = runner

	names := []string{"wolf-🐺", "a\u2028b", "a\u00a0b", "\ufeffbom", "e\u0301", "\u202eright", "\U0001d11e",
		"-leading", " leading space", "trailing space ", "a/b/../c", "x/y/", "\xed\xa0\x80surrogate", "\xf4\x90\x80\x80over"}
	for b := 0; b < 256; b++ {
		names = append(names, "d/"+string([]byte{byte(b)})+"x")
	}
	var code strings.Builder
	code.WriteString("import json, os\nbad, ran = [], [0]\ndef check(i, area, got, hexed):\n" +
		"    ran[0] += 1\n" +
		"    want = os.path.join(os.environ[area], bytes.fromhex(hexed).decode('utf-8', 'surrogateescape'))\n" +
		"    if got != want or type(got) is not str: bad.append(i)\n")
	checked := 0
	for _, name := range names {
		for _, area := range []string{"output", "scratch"} {
			expression, ok := toolreach.PythonPath("@" + area + "/" + name)
			if !ok {
				t.Fatalf("no Python path for @%s/%q", area, name)
			}
			fmt.Fprintf(&code, "check(%d, '%s', %s, '%s')\n", checked, area, expression, hex.EncodeToString([]byte(name)))
			checked++
		}
	}
	code.WriteString("print(json.dumps({'ran': ran[0], 'bad': bad}))\n")

	raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code.String()}, runner.Run)
	testutil.FailErr(t, "run rendered session paths in Portable Python", err)
	var out portablepython.ToolResponse
	testutil.FailErr(t, "decode Python result", json.Unmarshal([]byte(raw), &out))
	var result struct {
		Ran int   `json:"ran"`
		Bad []int `json:"bad"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.Stdout)), &result); err != nil || out.ExitCode != 0 || result.Ran != checked {
		t.Fatalf("guest did not evaluate every expression: exit=%d stdout=%q stderr=%q", out.ExitCode, out.Stdout, out.Stderr)
	}
	if len(result.Bad) != 0 {
		t.Fatalf("%d of %d rendered expressions named another path; first index %d", len(result.Bad), checked, result.Bad[0])
	}
}
