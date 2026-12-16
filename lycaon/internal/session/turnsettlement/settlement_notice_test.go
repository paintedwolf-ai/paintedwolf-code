package turnsettlement

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A settlement that stops a coordinator shows its code's catalog copy, never
// the bare code, for every notice it can raise.
func TestSettlementNoticesRenderCatalogCopy(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock catalog", err)
	notices := guidance.NewStaticRejectFormatter(hints)
	svc := &Service{}
	svc.SetNotices(notices)
	for _, code := range NoticeCodes() {
		blocked := svc.blockedNotice(code)
		want, ok := notices.Notice(code)
		if !ok || blocked.Code != code || blocked.Notice != want || blocked.Notice == code {
			t.Errorf("%s: notice %+v, catalog copy %q (found %v)", code, blocked, want, ok)
		}
	}
}
