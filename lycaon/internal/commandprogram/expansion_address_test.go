package commandprogram

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// directoryDispatch is a fixture directory frame without @label expansion.
type directoryDispatch struct {
	*fakeDispatch
}

func (d *directoryDispatch) Fork(ctx context.Context) (Dispatch, func(), error) {
	fork, release, err := d.fakeDispatch.Fork(ctx)
	return &directoryDispatch{fakeDispatch: fork.(*fakeDispatch)}, release, err
}

func (d *directoryDispatch) Directory() string { return d.cwd }

func newDirectoryFixture(t *testing.T) *evalFixture {
	t.Helper()
	f := newEvalFixture(t)
	f.ports.Dispatch = &directoryDispatch{fakeDispatch: &fakeDispatch{log: f.log, cwd: "/abs/api"}}
	return f
}

func TestAtWordsStayPlainInArgumentsAssignmentsAndRedirects(t *testing.T) {
	f := newDirectoryFixture(t)
	_, err := f.run(t, t.Context(), `echo @acme/ui -d @data/body.json @sources @output/result.json "@acme/ui" '@sources' \@acme/x @types/node @API @
x=@acme; echo "$x"
d=@data/body.json; echo "$d"
D=@sources env
external -- tool @acme/ui "@acme/ui" @output/result.json
echo redirected > @out`)
	testutil.FailErr(t, "run plain @ program", err)
	got := f.log.argv()
	want := []string{
		"echo @acme/ui -d @data/body.json @sources @output/result.json @acme/ui @sources @acme/x @types/node @API @",
		"echo @acme",
		"echo @data/body.json",
	}
	if !slices.Equal(got[:3], want) {
		t.Fatalf("argv =\n%q\nwant\n%q", got[:3], want)
	}
	if env := f.log.find(t, "env").environment; !slices.Contains(env, "D=@sources") {
		t.Fatalf("prefix assignment environment = %v", env)
	}
	if external := f.log.find(t, "external"); !slices.Equal(external.argv, []string{"external", "--", "tool", "@acme/ui", "@acme/ui", "@output/result.json"}) {
		t.Fatalf("external argv = %q", external.argv)
	}
	if got := f.publication.published["@out"]; got != "redirected\n" {
		t.Fatalf("at-prefixed redirect target published %q, want %q", got, "redirected\n")
	}
}

func TestOldOrDetachedAtLabelWordsStayLiteralWithoutRefusal(t *testing.T) {
	f := newDirectoryFixture(t)
	outcome, err := f.run(t, t.Context(), "echo before; cat @gone/file; echo after")
	testutil.FailErr(t, "run detached @label program", err)
	if outcome.Stop != nil {
		t.Fatalf("unexpected stop = %+v", outcome.Stop)
	}
	want := []string{"echo before", "cat @gone/file", "echo after"}
	if got := f.log.argv(); !slices.Equal(got, want) {
		t.Fatalf("dispatched %q want %q", got, want)
	}
}

func TestPwdVariablesFollowEachFramesDirectory(t *testing.T) {
	f := newDirectoryFixture(t)
	_, err := f.run(t, t.Context(), `echo "$PWD" "$OLDPWD"
cd web
echo "$PWD" "$OLDPWD"
(cd sub; echo "$PWD")
cd other | echo "$PWD"
echo "$PWD"
external -- fail 0
PWD=/typed; echo "$PWD"
cd web; echo "$PWD" "$OLDPWD"`)
	testutil.FailErr(t, "run directory program", err)
	var echoes []string
	for _, line := range f.log.argv() {
		if strings.HasPrefix(line, "echo") {
			echoes = append(echoes, line)
		}
	}
	want := []string{"echo /abs/api ", "echo /web /abs/api", "echo /sub", "echo /web", "echo /web", "echo /typed", "echo /web /web"}
	if !slices.Equal(echoes, want) {
		t.Fatalf("echoes = %q want %q", echoes, want)
	}
	env := f.log.find(t, "external").environment
	if !slices.Contains(env, "PWD=/web") || !slices.Contains(env, "OLDPWD=/abs/api") {
		t.Fatalf("external environment = %v", env)
	}
}
