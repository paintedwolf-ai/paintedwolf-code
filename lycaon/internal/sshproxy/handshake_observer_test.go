package sshproxy

import (
	"crypto/ed25519"
	"encoding/binary"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/lycaon/lycaon/internal/testutil"
)

func buildUnencryptedPacket(msgType byte, payloadLen int) []byte {
	padLen := byte(4)
	pktLen := 1 + 1 + payloadLen + int(padLen)
	buf := make([]byte, 4+pktLen)
	binary.BigEndian.PutUint32(buf[:4], uint32(pktLen))
	buf[4] = padLen
	buf[5] = msgType
	return buf
}

func TestHandshakeObserverTracksBannerAndNewKeysAcrossFragments(t *testing.T) {
	obs := &handshakeObserver{}
	serverStream := []byte("Welcome banner\r\nSSH-2.0-OpenSSH_9.9\r\npayload")
	for _, b := range serverStream {
		obs.observeServer([]byte{b})
	}

	var clientStream []byte
	clientStream = append(clientStream, []byte("SSH-2.0-OpenSSH_9.9\r\n")...)
	clientStream = append(clientStream, buildUnencryptedPacket(20, 64)...) // SSH_MSG_KEXINIT
	clientStream = append(clientStream, buildUnencryptedPacket(30, 36)...) // SSH_MSG_KEX_ECDH_INIT

	for _, b := range clientStream {
		obs.observeClient([]byte{b})
	}
	sawBanner, reachedAuth := obs.summary()
	if !sawBanner || reachedAuth {
		t.Fatalf("before NEWKEYS: sawBanner=%v reachedAuth=%v, want true/false", sawBanner, reachedAuth)
	}

	newKeys := buildUnencryptedPacket(sshMsgNewKeys, 0)
	for _, b := range newKeys {
		obs.observeClient([]byte{b})
	}
	sawBanner, reachedAuth = obs.summary()
	if !sawBanner || !reachedAuth {
		t.Fatalf("after NEWKEYS: sawBanner=%v reachedAuth=%v, want true/true", sawBanner, reachedAuth)
	}
}

func TestHandshakeObserverRejectsNonSSHTraffic(t *testing.T) {
	obs := &handshakeObserver{}
	obs.observeServer([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
	obs.observeClient([]byte("GET / HTTP/1.1\r\n\r\n"))
	sawBanner, reachedAuth := obs.summary()
	if sawBanner || reachedAuth {
		t.Fatalf("non-SSH traffic produced sawBanner=%v reachedAuth=%v", sawBanner, reachedAuth)
	}
}

func TestHandshakeObserverRetainsPresentedKeyForNegotiatedExchange(t *testing.T) {
	publicKey, _, err := ed25519.GenerateKey(nil)
	testutil.FailErr(t, "ed25519.GenerateKey failed", err)
	hostKey, err := ssh.NewPublicKey(publicKey)
	testutil.FailErr(t, "ssh.NewPublicKey failed", err)

	for _, test := range []struct {
		method string
		reply  byte
	}{
		{"curve25519-sha256", sshMsgKexReply},
		{"diffie-hellman-group-exchange-sha256", sshMsgDHGroupReply},
	} {
		t.Run(test.method, func(t *testing.T) {
			observer := &handshakeObserver{}
			observer.observeServer([]byte("SSH-2.0-fixture-server\r\n"))
			observer.observeClient([]byte("SSH-2.0-fixture-client\r\n"))
			observer.observeServer(fixtureKexInit("ecdh-sha2-nistp256," + test.method))
			observer.observeClient(fixtureKexInit(test.method + ",ecdh-sha2-nistp256"))

			payload := ssh.Marshal(struct {
				HostKey   []byte
				Exchange  []byte
				Signature []byte
			}{hostKey.Marshal(), []byte{1}, []byte{2}})
			if test.reply == sshMsgDHGroupReply {
				observer.observeServer(fixtureSSHPacket(sshMsgKexReply, payload))
				if observer.hostKey != nil {
					t.Fatal("group parameters recorded as a host key")
				}
			}
			for _, b := range fixtureSSHPacket(test.reply, payload) {
				observer.observeServer([]byte{b})
			}
			if observer.hostKey == nil || ssh.FingerprintSHA256(observer.hostKey) != ssh.FingerprintSHA256(hostKey) {
				t.Fatalf("presented host key = %v", observer.hostKey)
			}
			_, accepted := observer.summary()
			if accepted {
				t.Fatal("presenting a host key recorded as acceptance")
			}
			observer.observeClient(fixtureSSHPacket(sshMsgNewKeys, nil))
			_, accepted = observer.summary()
			if !accepted {
				t.Fatal("client NEWKEYS did not record acceptance")
			}
		})
	}
}

func fixtureKexInit(methods string) []byte {
	payload := make([]byte, 16)
	payload = binary.BigEndian.AppendUint32(payload, uint32(len(methods)))
	payload = append(payload, methods...)
	payload = append(payload, make([]byte, 9*4+5)...)
	return fixtureSSHPacket(sshMsgKexInit, payload)
}

func fixtureSSHPacket(message byte, payload []byte) []byte {
	packet := buildUnencryptedPacket(message, len(payload))
	copy(packet[6:], payload)
	return packet
}
