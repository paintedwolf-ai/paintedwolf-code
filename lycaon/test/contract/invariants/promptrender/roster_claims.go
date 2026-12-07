package promptrender

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type rosterRowClaim struct {
	agentID string
	text    string
}

type rosterClaims struct {
	// own is the roster text with every agent's indented lines removed.
	own  string
	rows []rosterRowClaim
}

// splitRosterClaims attributes the indented lines under each implement-spawn
// row "- **`id`** …" to that agent; the rest of the roster is the reader's.
func splitRosterClaims(text string) rosterClaims {
	var out rosterClaims
	var own []string
	current := -1
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "- **`"); ok {
			if id, _, ok := strings.Cut(rest, "`**"); ok {
				out.rows = append(out.rows, rosterRowClaim{agentID: id, text: line})
				current = len(out.rows) - 1
				own = append(own, line)
				continue
			}
		}
		if current >= 0 && strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "" {
			out.rows[current].text += "\n" + line
			continue
		}
		current = -1
		own = append(own, line)
	}
	out.own = strings.Join(own, "\n")
	return out
}

// checkImplementSpawnClaims checks the roster as the reader's own claims, and
// what each row's indented lines say about an agent as that agent's claims.
func checkImplementSpawnClaims(
	s *Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	checkBackticks bool,
) []string {
	split := splitRosterClaims(text)
	viols := checkClaimsOnce(s, label, split.own, auth, mode, posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, checkBackticks)
	for _, row := range split.rows {
		_, under, ok := strings.Cut(row.text, "\n")
		if !ok {
			continue
		}
		viols = append(viols, checkClaimsOnce(s, label+" row "+row.agentID, under, auth, mode, posture,
			toolvocabtest.SubjectNamedAgent(row.agentID), nil, nil, resolveNamed, checkBackticks)...)
	}
	return viols
}

// EvaluateImplementSpawnClaimsForTest is checkImplementSpawnClaims with the
// stock named-agent resolution.
func EvaluateImplementSpawnClaimsForTest(
	s *Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	checkBackticks bool,
) []string {
	return checkImplementSpawnClaims(s, label, text, auth, mode, posture, nil, checkBackticks)
}
