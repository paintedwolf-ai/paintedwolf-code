package commands

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// P1–P3, P6, Q7 and Q8 previously delivered a literal token or refused the
// header. The guest asserts opacity while the receiver checks exact bytes.
func TestPythonManagedRequestPlacements(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	if run.h.Commands.PortablePython() == nil {
		t.Fatal("staged portable Python runtime is required for managed request qualification")
	}
	value := "p@ss:" + "w\"or\\d&é"
	svc := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets
	put, err := svc.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: "placements", Name: "Request password", Purpose: "exercise encoding", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128})
	testutil.FailErr(t, "create synthetic password", err)
	ref := put.Metadata.Reference
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("receiver could not read request")
			return
		}
		var valid bool
		switch r.URL.Path {
		case "/basic":
			user, pass, ok := r.BasicAuth()
			valid = ok && user == "admin" && pass == value
		case "/literal-user":
			valid = r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte("a:b:pw"))
		case "/empty-user":
			user, pass, ok := r.BasicAuth()
			valid = ok && user == "" && pass == value
		case "/ref-user":
			valid = r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte(value+":pw"))
		case "/bearer":
			valid = r.Header.Get("Authorization") == "Bearer "+value
		case "/header":
			valid = r.Header.Get("X-Api-Key") == value
		case "/text":
			valid = r.Header.Get("Content-Type") == "text/plain" && string(body) == "token="+value
		case "/form":
			valid = r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" && string(body) == "b=2&a=1&a=&t="+url.QueryEscape(value)+"&b=3&&flag&x=%7e"
		case "/form-map":
			valid = r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" && string(body) == "token="+url.QueryEscape(value)
		case "/nested":
			var doc struct {
				Token  string
				Nested struct{ K []string }
			}
			valid = r.Header.Get("Content-Type") == "application/json" && json.Unmarshal(body, &doc) == nil && doc.Token == value && len(doc.Nested.K) == 1 && doc.Nested.K[0] == value
		case "/json":
			var doc struct {
				A   []string
				N   json.Number
				Big json.Number
				T   string
			}
			valid = json.Unmarshal(body, &doc) == nil && doc.N.String() == "1.10" && doc.Big.String() == "12345678901234567890" && doc.T == value && len(doc.A) == 1 && doc.A[0] == value
		case "/echo":
			valid = r.Header.Get("X-Api-Key") == value
			w.Header().Set("X-Echo", base64.StdEncoding.EncodeToString([]byte(value)))
			_, _ = io.WriteString(w, value)
		case "/exact-json":
			valid = string(body) == `{"n":1.10, "t":"é"}`
		case "/exact-prepared-json":
			valid = string(body) == `{"n": 1.1, "big": 12345678901234567890, "s": "\u00e9"}`
		case "/exact-form":
			valid = string(body) == "b=2&a=1&a=&b=%7E"
		case "/exact-binary":
			valid = bytes.Equal(body, []byte{0, 255})
		}
		if !valid {
			t.Errorf("incorrect wire placement on fixture route %s", r.URL.Path)
		}
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	const script = `import requests, sys, base64
url, token = sys.argv[1:]
assert len(token)==59
from requests.auth import HTTPBasicAuth
for auth in [("admin", token), HTTPBasicAuth("admin", token)]:
    assert requests.get(url+"/basic",auth=auth).status_code==200
assert requests.get(url+"/empty-user",auth=("",token)).status_code==200
assert requests.get(url+"/ref-user",auth=(token,"pw")).status_code==200
basic=base64.b64encode(("admin:"+token).encode()).decode()
assert requests.get(url+"/basic",headers={"Authorization":"Basic "+basic}).status_code==200
assert requests.get(url+"/bearer",headers={"Authorization":"Bearer "+token}).status_code==200
assert requests.get(url+"/header",headers={"X-Api-Key":LITERAL}).status_code==200
assert requests.post(url+"/text",headers={"Content-Type":"text/plain"},data="token="+token).status_code==200
assert requests.post(url+"/form",headers={"Content-Type":"application/x-www-form-urlencoded"},data="b=2&a=1&a=&t="+token+"&b=3&&flag&x=%7e").status_code==200
assert requests.post(url+"/nested",json={"token":token,"nested":{"k":[token]}}).status_code==200
assert requests.post(url+"/form-map",data={"token":token}).status_code==200
assert requests.post(url+"/exact-prepared-json",json={"n":1.10,"big":12345678901234567890,"s":"é"}).status_code==200
doc='{"n":1.10,"big":12345678901234567890,"t":"'+token+'","a":["'+token+'"]}'
assert requests.post(url+"/json",headers={"Content-Type":"application/json"},data=doc).status_code==200
assert requests.post(url+"/exact-json",headers={"Content-Type":"application/json"},data='{"n":1.10, "t":"é"}'.encode()).status_code==200
assert requests.post(url+"/exact-form",headers={"Content-Type":"application/x-www-form-urlencoded"},data="b=2&a=1&a=&b=%7E").status_code==200
assert requests.post(url+"/exact-binary",data=b"\x00\xff").status_code==200
for stream in [False, True]:
    r=requests.get(url+"/echo",headers={"X-Api-Key":token},stream=stream)
    assert r.headers["X-Echo"]==token
    assert b"".join(r.iter_content(4)).decode()==token
assert len(sys.argv[2])==59
print("placements-complete")`
	run.script.Steps = []wiring.CitableStep{
		{Tool: "python", Args: map[string]any{"code": strings.ReplaceAll(script, "LITERAL", strconv.Quote(ref)), "args": []any{server.URL, ref}}},
		{Command: "curl -s -u 'a:b:pw' " + server.URL + "/literal-user"},
		{Command: "curl -s -u ':" + ref + "' " + server.URL + "/empty-user"},
		{Command: "curl -s -u '" + ref + ":pw' " + server.URL + "/ref-user"},
	}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "exercise request placements")
	assertPythonContainment(t, run, value, "placements-complete")
	if hits.Load() != 21 {
		t.Fatalf("receiver got %d requests, want 21", hits.Load())
	}
	history, err := svc.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read uses", err)
	if len(history.Items) != 16 {
		t.Fatalf("use history has %d entries, want 16", len(history.Items))
	}
	for _, item := range history.Items {
		if item.Outcome != secretcap.UseResolved || item.Delivery != secretcap.DeliveryHandedOff {
			t.Fatal("resolved request was not recorded as handed off")
		}
	}
}

func grantPythonReceiver(t *testing.T, run *secretSinkRun, servers ...*httptest.Server) {
	t.Helper()
	var ports []uint16
	for _, server := range servers {
		ports = append(ports, uint16(server.Listener.Addr().(*net.TCPAddr).Port))
	}
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, ports, "python-request", "fixture", nil) {
		t.Fatal("granting fixture receiver failed")
	}
}

func assertPythonContainment(t *testing.T, run *secretSinkRun, value, marker string) {
	t.Helper()
	msgs, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	forms := append(secretmatch.EncodedForms(value), value, base64.StdEncoding.EncodeToString([]byte("admin:"+value)))
	var retained bytes.Buffer
	check := func(data string) {
		retained.WriteString(data)
		retained.WriteByte(0)
		for _, form := range forms {
			if strings.Contains(data, form) {
				t.Fatal("a retained surface contains protected material")
			}
		}
	}
	found := false
	for _, msg := range msgs {
		raw, err := json.Marshal(msg)
		testutil.FailErr(t, "encode stored transcript message", err)
		check(string(raw))
		check(msg.Content)
		if msg.Role == wire.MessageRoleTool && strings.Contains(msg.Content, marker) {
			found = true
		}
	}
	if !found {
		t.Errorf("guest completion or stop marker %s is absent", marker)
	}
	dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read receipt directory", err)
	if len(entries) == 0 {
		t.Fatal("no stored receipts")
	}
	for _, root := range []string{dir, run.dir} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if err == nil {
				check(string(data))
			}
			return err
		})
		testutil.FailErr(t, "scan retained files", err)
	}
	checkGuestLifecycleSweep(t, value, marker, retained.Bytes())
}
