package jq

import (
	"io"
	"sync"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// yqlib keeps its preferences, expression parser and memory hook in process
// globals, so its users take turns.
var yqlibTurn sync.Mutex

// WithYqlib runs use while no one else uses yqlib. What use waits for must be
// read or written through YieldingReader and YieldingWriter: the other end of
// a pipe may need the library first.
func WithYqlib(use func() error) error {
	yqlibTurn.Lock()
	defer yqlibTurn.Unlock()
	return use()
}

func yieldYqlib(wait func()) {
	reserve := yqlib.Reserve
	yqlib.Reserve = nil
	yqlibTurn.Unlock()
	defer func() {
		yqlibTurn.Lock()
		yqlib.Reserve = reserve
	}()
	wait()
}

// YieldingReader gives up the turn during each read.
type YieldingReader struct{ io.Reader }

func (r YieldingReader) Read(p []byte) (n int, err error) {
	yieldYqlib(func() { n, err = r.Reader.Read(p) })
	return n, err
}

// YieldingWriter gives up the turn during each write.
type YieldingWriter struct{ io.Writer }

func (w YieldingWriter) Write(p []byte) (n int, err error) {
	yieldYqlib(func() { n, err = w.Writer.Write(p) })
	return n, err
}
