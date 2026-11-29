package bgprocess

import (
	"errors"
	"io"
	"testing"
)

type countingPTY struct {
	exitedPTY
	n     int
	err   error
	calls int
}

func (p *countingPTY) Write([]byte) (int, error) {
	p.calls++
	return p.n, p.err
}

func TestPTYRetainsAcceptedPrefix(t *testing.T) {
	for _, tc := range []struct {
		n                  int
		writerErr, wantErr error
	}{
		{0, io.ErrClosedPipe, io.ErrClosedPipe}, {2, io.ErrClosedPipe, io.ErrClosedPipe},
		{2, nil, io.ErrShortWrite}, {4, nil, nil},
	} {
		pty := &countingPTY{n: tc.n, err: tc.writerErr}
		r := NewRegistry(DefaultConfig(), Hooks{})
		proc := &Process{Handle: "job", SessionID: "session", kind: processKindPTY, running: true, processIOState: processIOState{pty: pty}}
		r.jobs.sessions["session"] = map[string]*Process{"job": proc}
		n, err := r.Terminal.WritePTYCount("session", "job", []byte("test"))
		if n != tc.n || !errors.Is(err, tc.wantErr) || pty.calls != 1 {
			t.Fatalf("n=%d err=%v calls=%d", n, err, pty.calls)
		}
	}
}
