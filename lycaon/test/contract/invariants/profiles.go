package invariants

import "github.com/lycaon/lycaon/internal/sandbox"

// ToolProfilePattern selects the stock tool profile declarations.
const ToolProfilePattern = "lycaon/config/packs/painted-wolf/*/tools/profiles/*.yaml"

// ProfileFiles parses checkout declarations with the production profile loader.
func ProfileFiles(r *Run) map[string]sandbox.ToolProfile {
	return Part(r.Corpus, "profile declarations", func() (map[string]sandbox.ToolProfile, error) {
		scopes, err := sandbox.LoadPathScopes()
		if err != nil {
			return nil, err
		}
		profiles := map[string]sandbox.ToolProfile{}
		for _, path := range r.Glob(ToolProfilePattern) {
			profile, err := sandbox.ParseToolProfile(r.Bytes(path), scopes)
			if err != nil {
				return nil, err
			}
			profiles[path] = profile
		}
		return profiles, nil
	})
}
