package resourceguard

import (
	"fmt"
	"os"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// leakIgnores lists process-wide goroutines allowed after tests finish.
func leakIgnores() []goleak.Option {
	return []goleak.Option{
		// gobreaker's expiration goroutine is package-global and lives for the
		// life of the process.
		goleak.IgnoreTopFunction("github.com/sony/gobreaker.(*TwoStepCircuitBreaker).Counts"),

		// Client-specific transports keep idle connections for 90 seconds.
		goleak.IgnoreAnyFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("net/http.(*persistConn).writeLoop"),
		goleak.IgnoreAnyFunction("net/http.(*http2ClientConn).readLoop"),

		// The pending-wait reporters answer the runner's terminal signal and health cadence
		// for the life of the process.
		goleak.IgnoreTopFunction("github.com/lycaon/lycaon/internal/testutil.reportTerminalWaits"),
		goleak.IgnoreTopFunction("github.com/lycaon/lycaon/internal/testutil.reportAdvisoryWaits"),
	}
}

// VerifyNoLeaks runs teardown before checking package goroutines.
func VerifyNoLeaks(m *testing.M, beforeVerify func(), opts ...goleak.Option) {
	goleak.VerifyTestMain(leakCheckedMain{m: m, beforeVerify: beforeVerify, settle: handleSettle}, append(leakIgnores(), opts...)...)
}

// handleSettle bounds how long released handles may take to be returned after
// the last test; a handle still held then is a leak.
const handleSettle = 10 * time.Second

type leakCheckedMain struct {
	m            interface{ Run() int }
	beforeVerify func()
	settle       time.Duration
}

func (l leakCheckedMain) Run() int {
	handles := CaptureHandles()
	code := l.m.Run()
	if l.beforeVerify != nil {
		l.beforeVerify()
	}
	if code == 0 {
		if err := handles.CheckSettled(l.settle); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return code
}
