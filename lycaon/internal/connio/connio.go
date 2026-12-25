// Package connio holds what wrappers of a network connection must keep of it.
package connio

import (
	"bufio"
	"io"
	"net"
)

// CloseWrite ends the output of conn and leaves its input open, when conn can.
func CloseWrite(conn io.Writer) error {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// EarlyReader returns what buffered already holds, then what conn still sends.
// A server's hijacked reader must not be read further than that: at the end of
// the input it cancels the request it came from.
func EarlyReader(conn net.Conn, buffered *bufio.Reader) io.Reader {
	return io.MultiReader(io.LimitReader(buffered, int64(buffered.Buffered())), conn)
}
