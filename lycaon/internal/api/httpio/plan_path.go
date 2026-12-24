package httpio

import (
	"errors"
	"net/http"

	"github.com/lycaon/lycaon/internal/blueprint"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// planPathError answers a plan that cannot have its path because another file
// is there. Reports whether it handled err.
func (s *Responder) planPathError(w http.ResponseWriter, err error) bool {
	var occupied *blueprint.PathOccupiedError
	switch {
	case errors.As(err, &occupied):
		s.FailDetails(w, wire.ApiErrorCodeBlueprintPathTaken, map[string]any{
			"plan_path": occupied.To, "expected_path": occupied.From,
		}, occupied.Error())
	case errors.Is(err, blueprint.ErrPathTaken):
		s.Fail(w, wire.ApiErrorCodeBlueprintPathTaken, "another file is already at the plan's path")
	default:
		return false
	}
	return true
}
