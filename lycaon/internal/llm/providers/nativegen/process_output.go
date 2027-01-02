package nativegen

import (
	"errors"
	"io"
	"os"
	"time"
)

// engineOutput reads what the engine itself wrote. A process the engine
// started, such as a debugger its crash handler runs, can hold the pipe open
// after the engine is gone.
type engineOutput struct{ file *os.File }

// engineEnded makes reads stop at the end of what the pipe holds now.
func (o *engineOutput) engineEnded() { _ = o.file.SetReadDeadline(time.Unix(1, 0)) }

func (o *engineOutput) Read(p []byte) (int, error) {
	n, err := o.file.Read(p)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		return n, err
	}
	conn, err := o.file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var readErr error
	if err := conn.Control(func(fd uintptr) { n, readErr = readAvailable(fd, p) }); err != nil {
		return 0, err
	}
	if n == 0 && readErr == nil && len(p) > 0 {
		readErr = io.EOF
	}
	return n, readErr
}

func (o *engineOutput) Close() error { return o.file.Close() }
