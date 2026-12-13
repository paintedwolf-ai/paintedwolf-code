package toolcontract_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestMutatesContent(t *testing.T) {
	for _, name := range []string{"write", "content_apply"} {
		if !toolcontract.MutatesContent(name) {
			t.Fatalf("%q carries model-authored file content and should report MutatesContent=true", name)
		}
	}
	for _, name := range []string{"read", "grep", "command", "verify", "restore_version", "edit", "replace_lines", "code_rewrite", "jq_edit", ""} {
		if toolcontract.MutatesContent(name) {
			t.Fatalf("%q does not carry model-authored file content and should report MutatesContent=false", name)
		}
	}
}
