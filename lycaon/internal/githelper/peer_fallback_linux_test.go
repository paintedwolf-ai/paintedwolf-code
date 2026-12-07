package githelper

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPeerUsesBrokerVerdictForAttestedIdentity(t *testing.T) {
	self, err := os.Executable()
	testutil.FailErr(t, "resolve executable", err)
	binding, err := NewBinding(self)
	testutil.FailErr(t, "make binding", err)
	testutil.FailErr(t, "bind self", binding.Bind(os.Getpid()))
	listener, dir, err := Listen(t.Context(), "probe")
	testutil.FailErr(t, "listen", err)
	t.Cleanup(func() {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
		SetPeerIdentityVerifier(nil)
	})

	verify := func(t *testing.T) ([]byte, error) {
		t.Helper()
		sender, err := Dial(listener.Addr().String())
		testutil.FailErr(t, "dial", err)
		defer func() { _ = sender.Close() }()
		receiver, err := listener.AcceptUnix()
		testutil.FailErr(t, "accept", err)
		defer func() { _ = receiver.Close() }()
		testutil.FailErr(t, "write attested message", WriteIdentified(sender, []byte("probe")))
		return binding.Verify(t.Context(), receiver.UnixConn, time.Now().Add(time.Second))
	}
	if _, err := verify(t); err == nil {
		t.Fatal("the serving process is outside its own Git ancestry")
	}
	refused := errors.New("broker refused the attested process")
	verdict := refused
	SetPeerIdentityVerifier(func(peer int, helper, gitBinary string, served ServedProcess) error {
		if peer != os.Getpid() || helper != binding.helper || gitBinary != binding.gitBinary || served != binding.served {
			t.Fatalf("fallback got peer %d, helper %q, Git %q, served %+v", peer, helper, gitBinary, served)
		}
		return verdict
	})
	if data, err := verify(t); !errors.Is(err, refused) || len(data) != 0 {
		t.Fatalf("refused peer = %q, %v", data, err)
	}
	verdict = nil
	if data, err := verify(t); err != nil || string(data) != "probe" {
		t.Fatalf("verified peer = %q, %v", data, err)
	}
}
