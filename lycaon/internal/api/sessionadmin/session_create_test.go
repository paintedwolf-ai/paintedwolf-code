package sessionadmin

import (
	"testing"

	sessionposture "github.com/lycaon/lycaon/internal/session/posture"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestValidSessionPosture(t *testing.T) {
	for _, mode := range sessionposture.AllSessionPostures() {
		if !sessionposture.Valid(mode) {
			t.Fatalf("sessionposture.Valid(%q) = false, want true", mode)
		}
	}
	if sessionposture.Valid(wire.SessionPosture("bogus")) {
		t.Fatal(`sessionposture.Valid("bogus") = true, want false`)
	}
}
