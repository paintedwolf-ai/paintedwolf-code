package promptrender

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TemporaryStorageClaim is one distinct set of host inputs behind the
// temporary-storage claim of a cell that has a session scratch folder.
type TemporaryStorageClaim struct {
	External   bool
	PythonTool bool
	// Programs are the cell's private-temporary-folder programs, NUL-joined
	// in catalog order.
	Programs string
}

// ProgramList returns the claim's private-temporary-folder programs.
func (c TemporaryStorageClaim) ProgramList() []string {
	if c.Programs == "" {
		return nil
	}
	return strings.Split(c.Programs, "\x00")
}

func (sum *CartesianSummary) addTemporaryStorageClaim(claim TemporaryStorageClaim, n int) {
	if sum.TemporaryStorageClaims == nil {
		sum.TemporaryStorageClaims = map[TemporaryStorageClaim]int{}
	}
	sum.TemporaryStorageClaims[claim] += n
}

// temporaryClaimFacts are the host facts the temporary-folder claim reads
// besides the scratch folder itself.
var temporaryClaimFacts = map[string][2]any{
	"profile_command_external_exec": {false, true},
	"profile_has_python":            {false, true},
	"private_tmp_programs":          {[]string(nil), []string{"program"}},
}

// A cell without a scratch folder renders no temporary-folder claim: its
// render does not change when every claim fact flips. Every other cell
// records the host facts its claim is drawn from, so the claim can be executed
// against the runtime.
func observeTemporaryStorage(ctx context.Context, engine *prompts.FileTemplateEngine, label string, auth hoststate.TurnAuthority, sum *CartesianSummary) error {
	vars, err := prompts.Vars(auth.Reader, nil)
	if err != nil {
		return err
	}
	scratch, _ := vars["session_scratch_dir"].(string)
	if scratch == "" {
		var renders [2]string
		for i := range renders {
			flipped := maps.Clone(vars)
			for fact, values := range temporaryClaimFacts {
				flipped[fact] = values[i]
			}
			if renders[i], err = engine.Render(ctx, "partials/temporary-storage.md", flipped); err != nil {
				return err
			}
		}
		if renders[0] != renders[1] {
			sum.Violations = append(sum.Violations, fmt.Sprintf("%s: temporary-folder claim rendered without a scratch folder", label))
		}
		return nil
	}
	programs, _ := vars["private_tmp_programs"].([]string)
	sum.addTemporaryStorageClaim(TemporaryStorageClaim{
		External:   vars["profile_command_external_exec"] == true,
		PythonTool: vars["profile_has_python"] == true,
		Programs:   strings.Join(programs, "\x00"),
	}, 1)
	return nil
}
