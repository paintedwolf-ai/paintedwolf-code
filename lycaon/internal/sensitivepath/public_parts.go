package sensitivepath

import (
	"bytes"
	"encoding/pem"
	"io"
	"os"
)

// publicPartsLimit is far above a certificate bundle. A longer file keeps what
// its name says.
const publicPartsLimit = 1 << 20

var publicParts = map[string]bool{
	"CERTIFICATE": true, "TRUSTED CERTIFICATE": true, "X509 CERTIFICATE": true, "CERTIFICATE REQUEST": true,
	"NEW CERTIFICATE REQUEST": true, "X509 CRL": true, "PUBLIC KEY": true, "RSA PUBLIC KEY": true,
}

// holdsOnlyPublicParts reports a regular file of at least one PEM block in
// which every block is public and only blank or comment lines stand outside.
// Anything it cannot read whole is not.
func holdsOnlyPublicParts(path string) bool {
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > publicPartsLimit {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, publicPartsLimit+1))
	if err != nil || len(data) > publicPartsLimit {
		return false
	}
	blocks := 0
	for {
		// The decoder skips text and damaged blocks, so what precedes a block
		// is checked first.
		data = afterComments(data)
		block, rest := pem.Decode(data)
		if block == nil {
			return blocks > 0 && len(data) == 0
		}
		if !publicParts[block.Type] || !bytes.HasPrefix(data, []byte("-----BEGIN "+block.Type+"-----")) {
			return false
		}
		blocks, data = blocks+1, rest
	}
}

func afterComments(data []byte) []byte {
	for {
		data = bytes.TrimSpace(data)
		if len(data) == 0 || data[0] != '#' {
			return data
		}
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
}
