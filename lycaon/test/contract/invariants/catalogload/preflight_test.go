package catalogload

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/usernotice"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestPreflightNoticeCopy(t *testing.T) {
	cfg, err := usernotice.LoadNoticeDir(filepath.Join(contractcheck.RepoRoot(t), noticesDir))
	contractcheck.FailErr(t, "load notices", err)
	for _, code := range preflightProbeCodes {
		copy := usernotice.RenderCopy(cfg.UserNotices[code], nil)
		if strings.TrimSpace(copy.SuggestedAction) == "" || strings.TrimSpace(copy.Title) == "" {
			t.Errorf("preflight code %s needs a title and a suggested action", code)
		}
	}
}
