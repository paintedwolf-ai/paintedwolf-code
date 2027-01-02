package exec

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// processArguments leaves out the environment, which the kernel adds.
func processArguments(pid int) []byte {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil
	}
	count := binary.LittleEndian.Uint32(raw)
	_, rest, _ := bytes.Cut(raw[4:], []byte{0})
	fields := bytes.Split(bytes.TrimLeft(rest, "\x00"), []byte{0})
	return bytes.Join(fields[:min(int(count), len(fields))], []byte{0})
}
