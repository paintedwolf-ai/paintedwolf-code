package protectedpath

import (
	"io"
	"os"
	"slices"
	"strings"
)

// keyFileBytes is far above a certificate bundle. A longer file keeps what its
// name says.
const keyFileBytes = 1 << 20

// publicParts are the labels of PEM blocks that hold no secret.
var publicParts = []string{
	"CERTIFICATE", "TRUSTED CERTIFICATE", "X509 CERTIFICATE", "CERTIFICATE REQUEST", "NEW CERTIFICATE REQUEST",
	"X509 CRL", "PUBLIC KEY", "RSA PUBLIC KEY", "DH PARAMETERS",
}

// OnlyPublicParts reports text with at least one PEM block in which every
// block is public. A label counts at either end, so part of a file is judged too.
func OnlyPublicParts(text string) bool {
	found := false
	for _, marker := range []string{"-----BEGIN", "-----END"} {
		_, rest, more := strings.Cut(text, marker)
		for more {
			var after string
			after, rest, more = strings.Cut(rest, marker)
			label, _, closed := strings.Cut(after, "-----")
			if !closed || !slices.Contains(publicParts, strings.TrimPrefix(label, " ")) {
				return false
			}
			found = true
		}
	}
	return found
}

// HoldsPrivateKey reports whether text contains a private key block, or an end of it.
func HoldsPrivateKey(text string) bool {
	return strings.Contains(text, "PRIVATE KEY-----") || strings.Contains(text, "PRIVATE KEY BLOCK-----")
}

// StoresPrivateKey reports a private key saved in the file, whatever its name says.
func StoresPrivateKey(path string) bool {
	text, _ := readKeyFile(path)
	return HoldsPrivateKey(text)
}

// StoresOnlyPublicParts reports a file that was read to its end and holds only
// public parts.
func StoresOnlyPublicParts(path string) bool {
	text, whole := readKeyFile(path)
	return whole && OnlyPublicParts(text)
}

func readKeyFile(path string) (text string, whole bool) {
	// Opening a pipe would wait for its writer.
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, keyFileBytes+1))
	return string(raw), err == nil && len(raw) <= keyFileBytes
}
