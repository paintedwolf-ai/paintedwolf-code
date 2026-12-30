package gitcmd

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"os"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMediatedSSHRecoveryRequiresObservedSameTypeMismatch(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	c := confine.Confinement{Network: confine.NetworkProxyOnly, ProjectID: "test"}
	knownPath, err := confine.PrepareSSHKnownHosts(c)
	testutil.FailErr(t, "prepare known hosts", err)
	trusted, _, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "generate trusted key", err)
	known, err := ssh.NewPublicKey(trusted)
	testutil.FailErr(t, "marshal trusted key", err)
	testutil.FailErr(t, "write known hosts", os.WriteFile(knownPath, append([]byte("git.fixture.test "), ssh.MarshalAuthorizedKey(known)...), 0o600))
	other, _, err := ed25519.GenerateKey(rand.Reader)
	testutil.FailErr(t, "generate changed key", err)
	changed, err := ssh.NewPublicKey(other)
	testutil.FailErr(t, "marshal changed key", err)
	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	testutil.FailErr(t, "generate alternate key", err)
	alternate, err := ssh.NewPublicKey(&ecdsaKey.PublicKey)
	testutil.FailErr(t, "marshal alternate key", err)

	for _, tc := range []struct {
		name string
		key  ssh.PublicKey
		want confine.SSHFailureCause
	}{
		{"server banner only", nil, confine.SSHFailureNone},
		{"different algorithm", alternate, confine.SSHFailureHostKeyUnverified},
		{"same-type mismatch", changed, confine.SSHFailureHostKeyChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := confine.GitTransportAttempt{
				Ordinal: 1, Destination: "git.fixture.test:22", Host: "git.fixture.test",
				Port: 22, Outcome: confine.GitTransportCauseEstablished, SawServerBanner: true,
			}
			if tc.key != nil {
				attempt.PresentedHostKey = tc.key.Marshal()
			}
			in := gitSSHLaunchInput{
				commandLine: "git fetch origin", mediated: true, confinement: &c,
				failed: true, exitCode: 128,
				transport: confine.GitTransportObservation{
					Cause: confine.GitTransportCauseEstablished, Attempts: []confine.GitTransportAttempt{attempt},
				},
			}
			observation, refusals, suppress := evaluateGitSSHRecovery(t.Context(), in)
			if len(refusals) > 0 || !suppress {
				t.Fatalf("recovery introduced refusals: %+v suppress=%v", refusals, suppress)
			}
			if tc.want == confine.SSHFailureNone {
				if observation != nil {
					t.Fatalf("unwitnessed recovery = %+v", observation)
				}
				return
			}
			if observation == nil || observation.Cause != tc.want ||
				observation.PresentedHostKeyFingerprint != ssh.FingerprintSHA256(tc.key) {
				t.Fatalf("recovery = %+v, want %s and the observed fingerprint", observation, tc.want)
			}
			if tc.want == confine.SSHFailureHostKeyChanged &&
				(observation.TrustPath != knownPath || observation.KnownHostKeyFingerprint != ssh.FingerprintSHA256(known)) {
				t.Fatalf("missing trusted key fingerprint in recovery: %+v", observation)
			}
		})
	}
}

func TestMediatedGitSSHReportsAgentRequestOnlyWithAWithheldSocket(t *testing.T) {
	for _, tc := range []struct {
		agent string
		want  confine.SSHFailureCause
	}{
		{"", confine.SSHFailureRemoteOperation},
		{"/tmp/example-signing-agent.sock", confine.SSHFailureIdentitiesRequested},
	} {
		input := gitSSHLaunchInput{
			mediated: true, failed: true, requestedAgent: tc.agent,
			transport: confine.GitTransportObservation{
				Cause:    confine.GitTransportCauseEstablished,
				Attempts: []confine.GitTransportAttempt{{HostKeyAccepted: true}},
			},
		}
		got, refusals, _ := evaluateGitSSHRecovery(t.Context(), input)
		if got == nil || got.Cause != tc.want || got.AgentSocket != tc.agent || len(refusals) != 0 {
			t.Fatalf("agent socket %q recovery = %+v and refusals %+v", tc.agent, got, refusals)
		}
	}
}

func TestMediatedGitSSHDoesNotAssignAnAgentFailureToTheLastRemote(t *testing.T) {
	attempts := []confine.GitTransportAttempt{
		{Destination: "first.example:22", Outcome: confine.GitTransportCauseEstablished},
		{Destination: "second.example:22", Outcome: confine.GitTransportCauseEstablished, HostKeyAccepted: true},
	}
	input := gitSSHLaunchInput{
		mediated: true, failed: true, requestedAgent: "/tmp/example-signing-agent.sock",
		transport: confine.SummarizeGitTransport("exec", "git fetch --all", 128, true, "", "", "", "", 0, attempts),
	}
	if recovery, refusals, _ := evaluateGitSSHRecovery(t.Context(), input); recovery != nil || len(refusals) > 0 {
		t.Fatalf("ambiguous remote recovery = %+v and refusals %+v", recovery, refusals)
	}
}
