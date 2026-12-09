package page

import (
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRequireCaptureProcess_optionalWhenEmpty(t *testing.T) {
	if err := requireCaptureProcess(nil, "sess", "http://127.0.0.1:1/", ""); err != nil {
		testutil.FailErr(t, "requireCaptureProcess failed", err)
	}
}

func TestRequireCaptureProcess_missingHandle(t *testing.T) {
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	err := requireCaptureProcess(reg, "sess", "http://127.0.0.1:1/", "missing-handle")
	rej := &toolrejection.ToolReject{}
	ok := errors.As(err, &rej)
	if !ok || rej.Code != policycode.CaptureProcessNotRunning {
		t.Fatalf("got %#v", err)
	}
}
