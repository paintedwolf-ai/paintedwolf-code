package toolfeedback

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
)

// sessionAsksOnly reports a session under the ask capability ceiling.
func sessionAsksOnly(gc *oar.GuardContext) bool {
	return api.SessionMode(strings.TrimSpace(gc.Session.SessionMode)) == api.SessionModeAsk
}
