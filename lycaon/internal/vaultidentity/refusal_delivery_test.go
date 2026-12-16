package vaultidentity

import (
	"net"
	"testing"

	"github.com/lycaon/lycaon/internal/launchverify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// writeRecorder keeps the error of the client's request write.
type writeRecorder struct {
	net.Conn
	writeErr error
}

func (w *writeRecorder) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

// TestRefusalDeliveredBeforeTheRequestIsAResponse orders the exchange so the
// service answers and closes before the client writes its request, as the
// service does when it refuses an unverified caller. Every refusal reaches the
// caller as the service's typed response, never as a transport failure.
func TestRefusalDeliveredBeforeTheRequestIsAResponse(t *testing.T) {
	codes := []launchverify.Code{
		launchverify.CodeManifestUnreadable,
		launchverify.CodeProcessGone,
		launchverify.CodeExecutableUnreadable,
		launchverify.CodeExecutableMismatch,
		launchverify.CodeUIDMismatch,
		launchverify.CodeNoParent,
		launchverify.CodeProcessChanged,
		launchverify.CodeProcessTraced,
		launchverify.CodeNamespaceInvalid,
		launchverify.CodeForeignObject,
	}
	for _, code := range codes {
		t.Run(string(code), func(t *testing.T) {
			status := StatusRefused
			if code == launchverify.CodeManifestUnreadable {
				status = StatusUnavailable
			}
			want := Response{Status: status, Code: string(code), Message: "caller " + string(code)}
			path := shortSocketPath(t, "s.sock")
			listener, err := net.Listen("unix", path)
			testutil.FailErr(t, "listen", err)
			t.Cleanup(func() { listener.Close() })
			closed := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					closed <- err
					return
				}
				err = WriteFrame(conn, want)
				if closeErr := conn.Close(); err == nil {
					err = closeErr
				}
				closed <- err
			}()
			var recorder *writeRecorder
			client := NewClient(path)
			client.dial = func(path string) (net.Conn, error) {
				conn, err := dial(path)
				if err != nil {
					return nil, err
				}
				// The service has answered and closed before the request is written.
				testutil.FailErr(t, "service answer", <-closed)
				recorder = &writeRecorder{Conn: conn}
				return recorder, nil
			}
			defer client.Close()
			resp, err := client.Do(Request{Op: OpProbe})
			testutil.FailErr(t, "refused request", err)
			if recorder == nil || recorder.writeErr == nil {
				t.Fatal("the request write did not follow the service's close")
			}
			if resp.Status != want.Status || resp.Code != want.Code || resp.Message != want.Message || resp.LauncherPID != 0 {
				t.Fatalf("response = %+v, want %+v", resp, want)
			}
		})
	}
}
