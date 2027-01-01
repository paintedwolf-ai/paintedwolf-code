package approvals

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
)

func TestBuildTemplateVarsNamesMostSignificantFile(t *testing.T) {
	projectDir := t.TempDir()
	outsideDir := t.TempDir()
	insideRead := filepath.Join(projectDir, "read.txt")
	insideWrite := filepath.Join(projectDir, "write.txt")
	outsideRead := filepath.Join(outsideDir, "ext.txt")

	t.Run("prefers_write_over_read_inside_project", func(t *testing.T) {
		action := hitl.ProposedAction{
			Scope: hitl.ActionScope{ProjectDir: projectDir},
			Invocation: hitl.ActionInvocation{
				Tool:  "command",
				Files: []string{insideRead, insideWrite},
				NativePathTargets: []hitl.NativePathTarget{
					{Path: insideRead, Write: false},
					{Path: insideWrite, Write: true},
				},
			},
		}
		vars := ActionTemplateVars(action)
		if vars["path"] != insideWrite || vars["only_read"] != false {
			t.Fatalf("vars = %+v, want path=%q only_read=false", vars, insideWrite)
		}
	})

	t.Run("prefers_outside_file_over_inside_write", func(t *testing.T) {
		action := hitl.ProposedAction{
			Scope: hitl.ActionScope{ProjectDir: projectDir},
			Invocation: hitl.ActionInvocation{
				Tool:  "command",
				Files: []string{"", insideWrite, outsideRead},
				NativePathTargets: []hitl.NativePathTarget{
					{Path: "", Write: false},
					{Path: insideWrite, Write: true},
					{Path: outsideRead, Write: false},
				},
			},
		}
		vars := ActionTemplateVars(action)
		if vars["path"] != outsideRead || vars["only_read"] != true {
			t.Fatalf("vars = %+v, want path=%q only_read=true", vars, outsideRead)
		}
	})
}
