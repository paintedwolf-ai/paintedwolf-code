package turnsettlement

import (
	"maps"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
)

func stockNotices(t *testing.T) *usernotice.Config {
	t.Helper()
	cfg, err := usernotice.LoadNoticeDir(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load stock user notices", err)
	return cfg
}

// A settlement that stops a coordinator shows its code's user-notice copy for
// every notice it can raise, and a catalog lacking any of them is refused.
func TestSettlementNoticesRenderUserNoticeCopy(t *testing.T) {
	cfg := stockNotices(t)
	catalog := usernotice.NewCatalog(cfg)
	svc := &Service{}
	testutil.FailErr(t, "bind stock notices", svc.SetNotices(catalog))
	for _, code := range NoticeCodes() {
		want, _ := catalog.Render(code, nil)
		blocked := svc.blockedNotice(code)
		if blocked.Code != code || blocked.Notice == "" || blocked.Notice != want.Message {
			t.Errorf("%s: notice %+v, catalog copy %q", code, blocked, want.Message)
		}
	}
	for _, code := range NoticeCodes() {
		partial := *cfg
		partial.UserNotices = maps.Clone(cfg.UserNotices)
		delete(partial.UserNotices, code)
		if err := (&Service{}).SetNotices(usernotice.NewCatalog(&partial)); err == nil {
			t.Errorf("a catalog without %s was accepted", code)
		}
	}
}
