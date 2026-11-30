package sshproxy

import (
	"bytes"
	"encoding/binary"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

const (
	sshMsgKexInit        = 20
	sshMsgNewKeys        = 21
	sshMsgKexReply       = 31
	sshMsgDHGroupReply   = 33
	maxBannerInspect     = 1024
	maxKexPacketLen      = 65536
	maxKexPacketsInspect = 12
)

// handshakeObserver examines only the unencrypted negotiation already relayed
// for a managed Git SSH launch. It never opens or changes a connection.
type handshakeObserver struct {
	mu          sync.Mutex
	client      handshakeStream
	server      handshakeStream
	hostKey     ssh.PublicKey
	keyAccepted bool
}

type handshakeStream struct {
	buf     []byte
	algos   []string
	guesses bool
	banner  bool
	done    bool
	packets int
}

func (o *handshakeObserver) observeServer(p []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.server.observe(p, o.observeServerPacket)
}

func (o *handshakeObserver) observeClient(p []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.client.observe(p, func(packet []byte) {
		if packet[0] == sshMsgNewKeys && len(packet) == 1 {
			o.keyAccepted = true
		}
	})
}

func (s *handshakeStream) observe(p []byte, inspect func([]byte)) {
	if s.done {
		return
	}
	if !s.banner {
		amount := min(len(p), maxBannerInspect-len(s.buf))
		s.buf = append(s.buf, p[:amount]...)
		end, ok := consumeSSHBanner(s.buf)
		if !ok {
			s.done = len(s.buf) == maxBannerInspect
			return
		}
		s.banner = true
		excess := s.buf[end:]
		s.buf = nil
		s.observePackets(excess, inspect)
		p = p[amount:]
	}
	s.observePackets(p, inspect)
}

func (s *handshakeStream) observePackets(p []byte, inspect func([]byte)) {
	const headerLen = 5
	for len(p) > 0 && !s.done {
		if len(s.buf) < headerLen {
			n := min(len(p), headerLen-len(s.buf))
			s.buf = append(s.buf, p[:n]...)
			p = p[n:]
			if len(s.buf) < headerLen {
				return
			}
		}
		packetLen := int(binary.BigEndian.Uint32(s.buf[:4]))
		padding := int(s.buf[4])
		if padding < 4 || packetLen <= padding+1 || packetLen > maxKexPacketLen || s.packets >= maxKexPacketsInspect {
			s.done = true
			s.buf = nil
			return
		}
		n := min(len(p), 4+packetLen-len(s.buf))
		s.buf = append(s.buf, p[:n]...)
		p = p[n:]
		if len(s.buf) < 4+packetLen {
			return
		}
		packet := s.buf[headerLen : 4+packetLen-padding]
		if packet[0] == sshMsgKexInit && s.algos == nil {
			s.algos, s.guesses = kexMethods(packet[1:])
		}
		inspect(packet)
		s.done = packet[0] == sshMsgNewKeys
		s.packets++
		s.buf = s.buf[:0]
	}
}

func kexMethods(packet []byte) ([]string, bool) {
	const cookieSize = 16
	if len(packet) < cookieSize {
		return nil, false
	}
	packet = packet[cookieSize:]
	var methods []byte
	for field := range 10 {
		value, rest, ok := sshString(packet)
		if !ok {
			return nil, false
		}
		if field == 0 {
			methods = value
		}
		packet = rest
	}
	if len(packet) != 5 {
		return nil, false
	}
	return strings.Split(string(methods), ","), packet[0] != 0
}

func (o *handshakeObserver) observeServerPacket(packet []byte) {
	if o.hostKey != nil || o.client.guesses || o.server.guesses {
		return
	}
	message := negotiatedKexReply(o.client.algos, o.server.algos)
	if message == 0 || packet[0] != message {
		return
	}
	blob, rest, ok := sshString(packet[1:])
	if !ok {
		return
	}
	_, rest, ok = sshString(rest)
	if !ok {
		return
	}
	_, rest, ok = sshString(rest)
	if !ok || len(rest) > 0 {
		return
	}
	o.hostKey, _ = ssh.ParsePublicKey(blob)
}

func negotiatedKexReply(client, server []string) byte {
	for _, candidate := range client {
		for _, supported := range server {
			if candidate != supported {
				continue
			}
			switch candidate {
			case "diffie-hellman-group-exchange-sha1", "diffie-hellman-group-exchange-sha256":
				return sshMsgDHGroupReply
			case "curve25519-sha256", "curve25519-sha256@libssh.org",
				"ecdh-sha2-nistp256", "ecdh-sha2-nistp384", "ecdh-sha2-nistp521",
				"diffie-hellman-group1-sha1", "diffie-hellman-group14-sha1", "diffie-hellman-group14-sha256",
				"diffie-hellman-group15-sha512", "diffie-hellman-group16-sha512", "diffie-hellman-group17-sha512", "diffie-hellman-group18-sha512",
				"sntrup761x25519-sha512", "sntrup761x25519-sha512@openssh.com", "mlkem768x25519-sha256":
				return sshMsgKexReply
			default:
				return 0
			}
		}
	}
	return 0
}

func sshString(buf []byte) (value, rest []byte, ok bool) {
	if len(buf) < 4 {
		return nil, nil, false
	}
	size := int64(binary.BigEndian.Uint32(buf[:4]))
	body := buf[4:]
	if size > int64(len(body)) {
		return nil, nil, false
	}
	return body[:size], body[size:], true
}

func (o *handshakeObserver) summary() (sawServerBanner, hostKeyAccepted bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.server.banner, o.keyAccepted
}

func consumeSSHBanner(buf []byte) (int, bool) {
	offset := 0
	for offset < len(buf) {
		nl := bytes.IndexByte(buf[offset:], '\n')
		if nl < 0 {
			return 0, false
		}
		line := buf[offset : offset+nl]
		offset += nl + 1
		if bytes.HasPrefix(line, []byte("SSH-2.0-")) || bytes.HasPrefix(line, []byte("SSH-1.99-")) {
			return offset, true
		}
	}
	return 0, false
}
