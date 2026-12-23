package wiring

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/lycaon/lycaon/internal/app"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

var builtHosts struct {
	sync.Mutex
	hosts []builtHost
}

type builtHost struct {
	test    string
	manager weak.Pointer[session.Host]
}

func trackHost(test string, sa *app.ServeApp) {
	builtHosts.Lock()
	defer builtHosts.Unlock()
	builtHosts.hosts = append(builtHosts.hosts, builtHost{test: test, manager: weak.Make(sa.Sessions.Manager)})
}

// runReleasingHosts runs a package's tests and then fails the package when
// the hosts they closed stay reachable. Each retained host holds tens of
// megabytes, so a suite that leaks them grows until it exhausts the runner.
func runReleasingHosts(m *testing.M) int {
	// Process-global runtime polling and transports may initialize during the first host boot.
	nativeAllowance := 16
	code := resourceguard.Run(m, resourceguard.Budget{Goroutines: 16, NativeHandles: &nativeAllowance})
	if code != 0 {
		return code
	}
	retained := retainedHosts(time.Minute)
	if len(retained) == 0 {
		return code
	}
	builtHosts.Lock()
	built := len(builtHosts.hosts)
	builtHosts.Unlock()
	fmt.Fprintf(os.Stderr, "FAIL: %d of %d closed test hosts are still reachable; a process-wide registry "+
		"(observer list, hook, timer, or cache) still references them. Return a release from the registration "+
		"and track it in the host's resources. Retained by: %s\n", len(retained), built, strings.Join(retained, ", "))
	return 1
}

func retainedHosts(wait time.Duration) []string {
	deadline := time.Now().Add(wait)
	for {
		runtime.GC()
		var retained []string
		builtHosts.Lock()
		for _, host := range builtHosts.hosts {
			if host.manager.Value() != nil {
				retained = append(retained, host.test)
			}
		}
		builtHosts.Unlock()
		if len(retained) == 0 || time.Now().After(deadline) {
			return retained
		}
		time.Sleep(100 * time.Millisecond)
	}
}
