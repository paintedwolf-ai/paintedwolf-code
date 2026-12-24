package packageexec

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
)

// However a package run is written, it is one.
func TestPackageRunIsRecognizedHoweverItIsStarted(t *testing.T) {
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	service := offlineService(cat)
	for _, command := range []string{
		"npx cowsay@1.6.0 hello",
		"nice npx cowsay@1.6.0 hello",
		"nice -n 5 npx cowsay@1.6.0 hello",
		"xargs npx cowsay@1.6.0",
		"time npx cowsay@1.6.0 hello",
		"nohup npx cowsay@1.6.0 hello",
		"timeout 60 npx cowsay@1.6.0 hello",
		"find . -name x -exec npx cowsay@1.6.0 {} +",
		"bash -xc 'npx cowsay@1.6.0 hello'",
		"bash -ec 'npx cowsay@1.6.0 hello'",
		"bash -c 'eval \"npx cowsay@1.6.0 hello\"'",
		"npm --prefix web install cowsay@1.6.0",
	} {
		plan, err := commandsurface.ParsePlan(map[string]any{"command": command})
		if err != nil {
			t.Logf("the command surface refuses %q: %v", command, err)
			continue
		}
		if _, ok := service.catalog.classify(plan.Stages); !ok {
			t.Errorf("%q starts a package and is not recognized", command)
		}
	}
	for _, input := range []string{
		"npx cowsay@1.6.0 hello{Enter}",
		"npxx{Backspace} cowsay@1.6.0 hello{Enter}",
		"px cowsay@1.6.0 hello{Ctrl-A}n{Enter}",
		"npx cow{Tab}{Enter}",
		"{Up}{Enter}",
	} {
		if _, ok := service.ClassifyTerminalInput(input); !ok {
			t.Errorf("terminal input %q can start a package and is not recognized", input)
		}
	}
}
