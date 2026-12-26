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
	goleak.VerifyTestMain(leakCheckedMain{m: m, beforeVerify: beforeVerify}, append(leakIgnores(), opts...)...)
}

type leakCheckedMain struct {
	m            interface{ Run() int }
	beforeVerify func()
	handleSettle time.Duration
}

func (l leakCheckedMain) Run() int {
	handles := CaptureHandles()
	code := l.m.Run()
	if l.beforeVerify != nil {
		l.beforeVerify()
	}
	if code == 0 {
		settle := l.handleSettle
		if settle <= 0 {
			settle = DefaultHandleSettle
		}
		if err := handles.Wait(settle); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return code
}
