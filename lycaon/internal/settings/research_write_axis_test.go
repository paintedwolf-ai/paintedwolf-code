package settings

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestResearchToolsHaveNoPathWriteCrossing(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"web_search", "fetch_url"} {
		if toolcontract.WritesDeclaredPaths(name) {
			t.Fatalf("%s must not declare a path write", name)
		}
	}
}
