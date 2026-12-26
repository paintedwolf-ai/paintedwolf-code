package workspace

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var sampleOutput = sync.OnceValue(func() *os.File {
	f, err := os.CreateTemp("/tmp", "worker-retention-sample-*.json")
	if err != nil {
		panic(err)
	}
	return f
})

func sampleRetention(root, stage string, checkpoint bool, outcome string) {
	if !testing.Testing() {
		return
	}
	var pcs [50]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	var test, caller string
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, ".Test") && strings.HasSuffix(frame.File, "_test.go") {
			test = frame.Function
			break
		}
		if strings.HasSuffix(frame.Function, ".InspectBranch") {
			parent, _ := frames.Next()
			caller = parent.Function
		}
		if !more {
			break
		}
	}
	row := struct {
		Package, Root, Stage, Outcome, Test, Caller string
		Checkpoint bool
	}{filepath.Base(os.Args[0]), fmt.Sprintf("%x", sha256.Sum256([]byte(root))), stage, outcome, test, caller, checkpoint}
	if err := json.NewEncoder(sampleOutput()).Encode(row); err != nil {
		panic(err)
	}
}
