//go:build race

package helperprocess_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/helperprocess"
)

const raceRole = "PW_TEST_RACE_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(raceRole) {
	case "parent":
		race()
		out, _ := started("helper", helperprocess.Environment(os.Environ())).CombinedOutput()
		_, _ = os.Stdout.Write(out)
		os.Exit(0)
	case "helper":
		race()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// race writes one variable from two goroutines without order between them.
func race() {
	shared, done := 0, make(chan struct{})
	go func() {
		shared++
		close(done)
	}()
	shared++
	<-done
}

func started(role string, env []string) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	cmd := exec.Command(self) //nolint:gosec,noctx // The test binary itself; it ends by itself.
	cmd.Env = append(env, raceRole+"="+role)
	return cmd
}

// A race in the process that starts a helper and one in the helper are both reported.
func TestAHelperThatEndsAtOnceStillReportsItsRaces(t *testing.T) {
	out, err := started("parent", os.Environ()).CombinedOutput()
	if err == nil {
		t.Errorf("the starting process ended without an error")
	}
	if got := strings.Count(string(out), "WARNING: DATA RACE"); got != 2 {
		t.Errorf("%d races reported, want one of each process:\n%s", got, out)
	}
}
