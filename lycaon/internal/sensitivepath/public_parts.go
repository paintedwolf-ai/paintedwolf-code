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
// which every block is public. Anything it cannot read whole is not.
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
	// A damaged block is skipped by the decoder, so every opening line counts.
	opened := bytes.Count(data, []byte("-----BEGIN"))
	blocks := 0
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if !publicParts[block.Type] {
			return false
		}
		blocks++
	}
	return blocks > 0 && blocks == opened
}
