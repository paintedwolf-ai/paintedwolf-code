package commandrun

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Stream names an output stream in its digest.
type Stream byte

const (
	Stdout Stream = 1
	Stderr Stream = 2
)

const digestVersion byte = 1

var errOutputSize = errors.New("command output does not have its recorded size")

// Digest identifies the complete bytes of one stream under the key of its
// command. It fails rather than cover a part of the output. A nil output is a
// stream the command did not have, which differs from an empty one.
func Digest(key []byte, stream Stream, output io.Reader, size int64) (string, error) {
	mac := hmac.New(sha256.New, key)
	if output == nil {
		_, _ = mac.Write([]byte{digestVersion, byte(stream), 0})
		return hex.EncodeToString(mac.Sum(nil)), nil
	}
	header := binary.BigEndian.AppendUint64([]byte{digestVersion, byte(stream), 1}, uint64(size))
	_, _ = mac.Write(header)
	read, err := io.Copy(mac, output)
	if err != nil {
		return "", fmt.Errorf("read command output: %w", err)
	}
	if read != size {
		return "", fmt.Errorf("%w: read %d of %d bytes", errOutputSize, read, size)
	}
	return hex.EncodeToString(mac.Sum(nil)), nil
}
