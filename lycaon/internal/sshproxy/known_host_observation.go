package sshproxy

import (
	"errors"
	"net"
	"os"
	"strconv"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// HostKeyObservation describes the key shown on the agent's own connection.
type HostKeyObservation struct {
	PresentedType        string
	PresentedFingerprint string
	KnownFingerprint     string
	KnownFile            string
}

// ObserveKnownHostKey compares an observed public key with the exact files
// configured for the managed launch. A different algorithm is not a key change.
func ObserveKnownHostKey(files []string, host string, port uint16, keyBlob []byte) HostKeyObservation {
	key, err := ssh.ParsePublicKey(keyBlob)
	if err != nil {
		return HostKeyObservation{}
	}
	out := HostKeyObservation{PresentedType: key.Type(), PresentedFingerprint: ssh.FingerprintSHA256(key)}
	if host == "" || port == 0 {
		return out
	}
	var readable []string
	for _, file := range files {
		if _, err := os.Stat(file); err == nil {
			readable = append(readable, file)
		}
	}
	if len(readable) == 0 {
		return out
	}
	check, err := knownhosts.New(readable...)
	if err != nil {
		return out
	}
	address := net.JoinHostPort(host, strconv.Itoa(int(port)))
	peer := &net.TCPAddr{IP: net.ParseIP(host), Port: int(port)}
	var mismatch *knownhosts.KeyError
	if !errors.As(check(address, peer, key), &mismatch) {
		return out
	}
	for _, expected := range mismatch.Want {
		if expected.Key.Type() == key.Type() {
			out.KnownFingerprint = ssh.FingerprintSHA256(expected.Key)
			out.KnownFile = expected.Filename
			break
		}
	}
	return out
}
