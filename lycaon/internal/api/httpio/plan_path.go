package httpio

import (
	"errors"
	"net/http"

	"github.com/lycaon/lycaon/internal/blueprint"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// planPathError answers a use of a plan whose move could not be finished.
// Reports whether it handled err.
func (s *Responder) planPathError(w http.ResponseWriter, err error) bool {
	var unfinished *blueprint.UnfinishedMoveError
	if !errors.As(err, &unfinished) {
		return false
	}
	details := map[string]any{
		"plan_path": unfinished.To, "expected_path": unfinished.From,
		"path_occupied": unfinished.Occupied, "reason": unfinished.Cause.Error(),
	}
	if unfinished.Occupied {
		details["reveal_path"] = unfinished.From
	}
	s.FailDetails(w, wire.ApiErrorCodeBlueprintMoveUnfinished, details, unfinished.Error())
	return true
}
