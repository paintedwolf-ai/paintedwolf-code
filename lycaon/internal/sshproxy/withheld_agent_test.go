package sshproxy

import (
	"bytes"
	"testing"
)

func TestWithheldAgentReportsOnlyAnIdentityRequest(t *testing.T) {
	request := []byte{0, 0, 0, 1, agentRequestIdentities}
	unsupported := []byte{0, 0, 0, 2, 27, 0}
	for _, test := range []struct {
		name    string
		request []byte
		want    []byte
		count   int
	}{
		{"identities", append(bytes.Clone(request), request...), []byte{0, 0, 0, 5, agentIdentitiesAnswer, 0, 0, 0, 0}, 1},
		{"unsupported extension", unsupported, []byte{0, 0, 0, 1, agentFailure}, 0},
		{"extension then identities", append(bytes.Clone(unsupported), request...), []byte{0, 0, 0, 1, agentFailure, 0, 0, 0, 5, agentIdentitiesAnswer, 0, 0, 0, 0}, 1},
		{"truncated", request[:4], nil, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var wire bytes.Buffer
			count := 0
			serveEmptyAgent(&wire, bytes.NewReader(test.request), func() { count++ })
			if count != test.count || !bytes.Equal(wire.Bytes(), test.want) {
				t.Fatalf("witnesses %d, response %v", count, wire.Bytes())
			}
		})
	}
}
