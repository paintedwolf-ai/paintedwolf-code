package objective

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
)

// maxSuiteEvent bounds one test event line; a longer one cannot be read.
const maxSuiteEvent = 1 << 20

// SuiteStream reads the go test -json events a check run prints, for a declared
// package or package::test selector.
type SuiteStream struct {
	pkg, test string

	mu                sync.Mutex
	line              []byte
	malformed         bool
	verdict           string
	running, finished map[string]bool
	skipped           int
}

// NewSuiteStream reads the events of one selector.
func NewSuiteStream(selector string) *SuiteStream {
	pkg, test, _ := strings.Cut(selector, "::")
	return &SuiteStream{pkg: pkg, test: test, running: map[string]bool{}, finished: map[string]bool{}}
}

func (s *SuiteStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	for len(p) > 0 && !s.malformed {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			s.line = append(s.line, p...)
			s.malformed = len(s.line) > maxSuiteEvent
			break
		}
		s.event(append(s.line, p[:end]...))
		s.line, p = s.line[:0], p[end+1:]
	}
	return n, nil
}

func (s *SuiteStream) event(line []byte) {
	var event struct{ Action, Package, Test string }
	if json.Unmarshal(line, &event) != nil {
		s.malformed = true
		return
	}
	if event.Package != s.pkg {
		return
	}
	if event.Test == "" {
		if event.Action == "fail" {
			s.verdict = "fail"
		} else if event.Action == "pass" && s.verdict != "fail" {
			s.verdict = "pass"
		}
		return
	}
	if s.test != "" && event.Test != s.test {
		return
	}
	switch event.Action {
	case "run":
		s.running[event.Test] = true
	case "pass", "fail", "skip":
		if !s.running[event.Test] {
			s.malformed = true
			return
		}
		delete(s.running, event.Test)
		if event.Action == "skip" {
			s.skipped++
		} else if prev, seen := s.finished[event.Test]; !seen || prev {
			s.finished[event.Test] = event.Action == "pass"
		}
	}
}

// Observation counts the tests that ran and reports their verdict, and whether
// every selected test was skipped. A final package pass alone also describes a
// package with no tests, so only run and terminal pairs count. A malformed or
// cut off stream observes nothing.
func (s *SuiteStream) Observation() (count int, verdict string, skipped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.line) > 0 {
		s.event(s.line)
		s.line = nil
	}
	if s.malformed || s.verdict == "" || len(s.running) != 0 {
		return 0, "", false
	}
	verdict = s.verdict
	if s.test != "" && len(s.finished) > 0 {
		verdict = "pass"
	}
	for _, passed := range s.finished {
		if !passed {
			verdict = "fail"
		}
	}
	return len(s.finished), verdict, len(s.finished) == 0 && s.skipped > 0
}
