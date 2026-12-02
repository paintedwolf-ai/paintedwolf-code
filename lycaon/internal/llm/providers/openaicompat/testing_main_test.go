package openaicompat

import (
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"testing"

	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) { guidancetestsetup.Install(); resourceguard.VerifyNoLeaks(m, nil) }

func newFixtureProvider(t *testing.T, id, baseURL, key string, models []modelinfo.Entry) *Provider {
	t.Helper()
	p := New(id, baseURL, key, models)
	t.Cleanup(p.CloseIdleConnections)
	return p
}
