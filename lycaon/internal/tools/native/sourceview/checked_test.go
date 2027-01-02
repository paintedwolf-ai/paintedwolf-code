package sourceview

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A check lets through the writes that its reason is true of, on its own path.
func TestACheckAdmitsOnlyWhatItsReasonIsTrueOf(t *testing.T) {
	const path = "/work/src"
	compared, err := CheckReplaced(context.Background(), tools.ToolContext{}, path)
	testutil.FailErr(t, "check", err)
	effects := map[string]Effect{
		"create":        {Op: api.SourceChangeOpCreate},
		"write":         {Op: api.SourceChangeOpWrite},
		"remove":        {Op: api.SourceChangeOpDelete},
		"remove moved":  {Op: api.SourceChangeOpDelete, MovedTo: "/work/copy"},
		"remove folder": {Op: api.SourceChangeOpDelete, Folder: true},
		"remove tree":   {Op: api.SourceChangeOpDelete, Folder: true, Recursive: true},
		"rename":        {Op: api.SourceChangeOpRename},
		"permissions":   {Op: api.SourceChangeOpWrite, Metadata: true},
	}
	everything := []string{"create", "write", "remove", "remove moved", "remove folder", "remove tree", "rename", "permissions"}
	for name, row := range map[string]struct {
		checked Checked
		admits  []string
	}{
		"none":         {Checked{}, nil},
		"compared":     {compared, everything},
		"new entry":    {NewEntry(path), []string{"create"}},
		"edited":       {Edited(path), []string{"create", "write", "remove", "remove moved", "permissions"}},
		"kept":         {Kept(path), []string{"permissions"}},
		"moved away":   {MovedAway(path, "/work/copy"), []string{"remove moved"}},
		"renamed":      {Renamed(path), []string{"rename", "remove", "remove moved"}},
		"empty folder": {EmptyFolder(path), []string{"remove folder"}},
	} {
		admits := map[string]bool{}
		for _, effect := range row.admits {
			admits[effect] = true
		}
		for what, effect := range effects {
			for at, covered := range map[string]bool{path: true, path + "/a.go": true, "/work": false, path + "2": false, "": false} {
				effect.Path = at
				err := row.checked.Admit(effect)
				if want := admits[what] && covered; want != (err == nil) || err != nil && !errors.Is(err, ErrUnchecked) {
					t.Errorf("%s, %s at %q: %v, want admitted %t", name, what, at, err, want)
				}
			}
		}
	}
	if err := compared.At("/elsewhere").Admit(Effect{Path: "/elsewhere", Op: api.SourceChangeOpWrite}); !errors.Is(err, ErrUnchecked) {
		t.Errorf("a check of one folder let a write in another through: %v", err)
	}
}
