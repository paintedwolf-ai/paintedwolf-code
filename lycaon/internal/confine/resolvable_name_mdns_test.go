//go:build !linux

package confine_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// mdnsAnswerBound bounds the wait for mDNSResponder to register and answer
// the name. The registration is this test's precondition, not its verdict: a
// responder that never answers ends the test with its transcript instead of
// holding the confinement run until the job is cancelled.
const mdnsAnswerBound = 30 * time.Second

// registerResolvableName publishes a unique .local name that only mDNSResponder
// can answer. Hosts-file names resolve in-process even under deny, and some
// runner images list the machine's own name there.
func registerResolvableName(t *testing.T) string {
	t.Helper()
	label := fmt.Sprintf("pw-confine-%d-%d", os.Getpid(), time.Now().UnixNano())
	name := label + ".local"
	reg := exec.Command("/usr/bin/dns-sd", "-lo", "-P", label, "_pwconfine._udp", "local", "9", name, resolvableNameAddr)
	output, err := reg.StdoutPipe()
	testutil.FailErr(t, "open dns-sd output", err)
	reg.Stderr = reg.Stdout
	testutil.FailErr(t, "start dns-sd registration", reg.Start())
	t.Cleanup(func() {
		_ = reg.Process.Kill()
		_ = reg.Wait()
	})
	// dns-sd answers once for the record: registered, or why not.
	type registration struct{ reply, transcript string }
	answered := make(chan registration, 1)
	go func() {
		var seen strings.Builder
		for lines := bufio.NewScanner(output); lines.Scan(); {
			seen.WriteString(lines.Text() + "\n")
			if strings.Contains(lines.Text(), "Got a reply for record "+name) {
				answered <- registration{lines.Text(), seen.String()}
				return
			}
		}
		answered <- registration{transcript: seen.String()}
	}()
	bound, cancel := context.WithTimeout(t.Context(), mdnsAnswerBound)
	defer cancel()
	var got registration
	select {
	case got = <-answered:
	case <-bound.Done():
		// Ending dns-sd closes its output, so the reader returns what it saw.
		_ = reg.Process.Kill()
		got = <-answered
		t.Fatalf("mDNSResponder did not answer the registration of %s within %s:\n%s", name, mdnsAnswerBound, got.transcript)
	}
	if !strings.Contains(got.reply, "Name now registered and active") {
		t.Fatalf("dns-sd did not register %s:\n%s", name, got.transcript)
	}
	for {
		probe, cancelProbe := context.WithTimeout(bound, 5*time.Second)
		out, resolveErr := exec.CommandContext(probe, resolveProbe[0], append(resolveProbe[1:], name)...).CombinedOutput()
		cancelProbe()
		if resolveErr == nil && strings.TrimSpace(string(out)) == resolvableNameAddr {
			return name
		}
		select {
		case <-bound.Done():
			probe, _ := exec.LookPath(resolveProbe[0])
			t.Fatalf("registered name %s did not resolve to %s through %s within %s: err=%v output=%q", name, resolvableNameAddr, probe, mdnsAnswerBound, resolveErr, out)
		case <-time.After(50 * time.Millisecond):
		}
	}
}
