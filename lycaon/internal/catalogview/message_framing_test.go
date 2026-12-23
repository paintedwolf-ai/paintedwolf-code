package catalogview_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// messageTemplates are the units a pack replaces to frame each kind of page.
// before is what the unit writes ahead of the messages.
var messageTemplates = []struct {
	unit    string
	before  string
	framing func(workerrecords.MessageFraming) workerrecords.PageFraming
	bound   int
}{
	{"guidance/worker-message-content", "", func(f workerrecords.MessageFraming) workerrecords.PageFraming { return f.Coordinator }, workerrecords.MaxHistoryPageBytes},
	{"guidance/worker-message-content", "", func(f workerrecords.MessageFraming) workerrecords.PageFraming { return f.Worker }, workerrecords.MaxHistoryPageBytes},
	{"guidance/worker-round-content", "{% for part in charter %}{{ part.goal }}\n{% endfor %}", func(f workerrecords.MessageFraming) workerrecords.PageFraming { return f.Round }, workerrecords.MaxFrameInstructionBytes},
}

func buildWithTemplate(t *testing.T, unit, template string) (*catalogview.View, error) {
	t.Helper()
	stock, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent", err)
	pack := fixturePack(t, "acme/framing", map[string]string{unit + ".md": template})
	desired := extpacks.EmptyDesired()
	desired.Packs = []extpacks.DesiredPack{{ID: pack.Pack.ID}}
	desired.Own[unit] = pack.Pack.ID
	eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: append(stock, pack), Desired: desired})
	if loaded := eff.Loaded[unit]; loaded.WinnerPackID != pack.Pack.ID {
		t.Fatalf("%s is loaded from %q", unit, loaded.WinnerPackID)
	}
	return catalogview.Build(t.Context(), configlayout.FindModuleRoot(), eff)
}

// The framing a view reports is the one its own templates write, however wide,
// and a pack whose framing leaves no room for the largest message, or that
// does not show each value once, is refused.
func TestMessageFramingFollowsThePackInForce(t *testing.T) {
	const values = "{{ message.worker }} {{ message.number }} {{ message.reply_to }} {{ message.body }} {{ message.artifact }}"
	for i, tc := range messageTemplates {
		page := func(message string) string {
			return tc.before + "{% if messages %}<{% for message in messages %}" + message + "{% endfor %}>{% endif %}"
		}
		measured := func(padding int) workerrecords.PageFraming {
			view, err := buildWithTemplate(t, tc.unit, page(values+strings.Repeat("-", padding)))
			testutil.FailErr(t, fmt.Sprintf("build with %d bytes of padding", padding), err)
			return tc.framing(*view.MessageFraming)
		}
		narrow := measured(0)
		wide := measured(100)
		if wide.Message != narrow.Message+100 || wide.Page != narrow.Page {
			t.Fatalf("%d: %s: 100 bytes more on each message moved the framing from %+v to %+v", i, tc.unit, narrow, wide)
		}
		room := tc.bound - narrow.Bytes(workerrecords.MaxMessageBodyBytes)
		for name, message := range map[string]string{
			"no room for the largest message": values + strings.Repeat("-", room+1),
			"a body shown twice":              values + " {{ message.body }}",
			"a body left out":                 strings.ReplaceAll(values, "{{ message.body }}", ""),
			"a number left out":               strings.ReplaceAll(values, "{{ message.number }}", ""),
		} {
			if _, err := buildWithTemplate(t, tc.unit, page(message)); err == nil {
				t.Errorf("%d: %s: a pack with %s loads", i, tc.unit, name)
			}
		}
	}
}
