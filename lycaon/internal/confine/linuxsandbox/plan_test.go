package linuxsandbox

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/linuxbus"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPlanRoundTripSortsAndDedupes(t *testing.T) {
	t.Parallel()
	in := Plan{
		Version: PlanVersion,
		Attest:  Attest{HostNamespaces: map[string]string{NamespaceUser: "user:[1]"}},
		Filesystem: Filesystem{
			WriteRoots: []string{"/b", "/a", "/a", ""},
			Hidden:     []string{"/z/y", "/z"},
			Restored:   []string{"/z/y/ok"},
		},
		Network: Network{Mode: NetworkDeny},
	}
	raw, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	out, err := DecodePlan(raw)
	if err != nil {
		t.Fatalf("DecodePlan: %v", err)
	}
	if got, want := out.Filesystem.WriteRoots, []string{"/a", "/b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("WriteRoots = %v, want %v", got, want)
	}
	if got, want := out.Filesystem.Hidden, []string{"/z", "/z/y"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Hidden = %v, want %v", got, want)
	}
	if out.Attest.HostNamespaces[NamespaceUser] != "user:[1]" || out.Network.Mode != NetworkDeny {
		t.Fatalf("round trip lost fields: %+v", out)
	}
}

func TestPlanRoundTripPreservesNonUTF8PathBytes(t *testing.T) {
	t.Parallel()
	rawDir := "/tmp/a\xffb"
	rawFile := rawDir + "/c\xfed"
	in := Plan{
		Version: PlanVersion,
		Attest:  Attest{HostNamespaces: map[string]string{NamespaceUser: "user:[1]"}},
		Filesystem: Filesystem{
			WriteRoots:             []string{rawDir},
			WriteFiles:             []string{rawFile},
			ControlPlaneWriteFiles: []string{rawFile},
			WriteOnlyFiles:         []string{rawFile},
			ReadOnly:               []string{rawDir + "/ro\xff"},
			Hidden:                 []string{rawDir + "/hid\xfe"},
			Restored:               []string{rawDir + "/hid\xfe/ok\xfd"},
			ReadOnlyNames:          []NamedFloor{{Below: rawDir, Name: "n\xff"}},
			PinnedAncestors:        []string{rawDir},
		},
		Network: Network{
			Mode:                NetworkDeny,
			SessionSocketRoot:   rawDir,
			ReviewedSocketRoots: []string{rawDir + "/sock\xff"},
			SocketGrants:        []SocketGrant{{Path: rawDir + "/s\xff.sock", FD: SocketReferenceFD}},
		},
	}
	encoded, err := in.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	out, err := DecodePlan(encoded)
	if err != nil {
		t.Fatalf("DecodePlan: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("non-UTF-8 plan round trip changed bytes:\ngot  %+v\nwant %+v", out, in)
	}
}

func TestCredentialReadRequiresItsPolicyAndCannotDelegateOrChangeTransport(t *testing.T) {
	policy, err := linuxbus.LoadCredentialReadPolicy()
	if err != nil {
		t.Fatalf("load credential policy: %v", err)
	}
	for _, read := range []bool{false, true} {
		for _, frozen := range []bool{false, true} {
			for _, delegated := range []DelegatedService{"", DelegatedNixDaemon} {
				network := Network{Mode: NetworkDeny, SocketGrants: []SocketGrant{{Path: "/run/user/1/bus", FD: SocketReferenceFD, CredentialRead: read, Delegated: delegated}}}
				if frozen {
					network.CredentialReadPolicy = &policy
				}
				err := (Plan{Version: PlanVersion, Network: network}).Validate()
				valid := read == frozen && (!read || delegated == "")
				if (err == nil) != valid {
					t.Fatalf("read=%t policy=%t delegated=%q: %v", read, frozen, delegated, err)
				}
				if read && valid {
					for _, request := range []SocketRequest{
						{Op: OpConnect, Unix: "/run/user/1/bus", Stream: true},
						{Op: OpConnect, Unix: "/run/user/1/bus", Seqpacket: true},
						{Op: OpConnect, Unix: "/run/user/1/bus"},
					} {
						decision := network.Decide(request)
						if (decision.Action == Perform) != request.Stream {
							t.Fatalf("credential protocol admitted the wrong socket transport: %+v => %+v", request, decision)
						}
					}
				}
			}
		}
	}
}

func TestDecodePlanRefusesOtherVersions(t *testing.T) {
	t.Parallel()
	for _, version := range []int{0, PlanVersion - 1, PlanVersion + 1} {
		_, err := DecodePlan([]byte(fmt.Sprintf(`{"version":%d}`, version)))
		var unsupported *Unsupported
		if !errors.As(err, &unsupported) || unsupported.Code != UnsupportedPlanVersion {
			t.Fatalf("version %d: %v", version, err)
		}
	}
	if _, err := DecodePlan([]byte(`{`)); err == nil {
		t.Fatal("malformed plan decoded")
	}
	for _, shape := range []string{
		`{"version":%d,"credential_read":true}`,
		`{"version":%d,"network":{"credential_reed":true}}`,
		`{"version":%d} {}`,
	} {
		if _, err := DecodePlan([]byte(fmt.Sprintf(shape, PlanVersion))); err == nil {
			t.Fatalf("unknown or ambiguous boundary shape decoded: %s", shape)
		}
	}
}

func TestValidateNamesWhatTheHelperCannotExpress(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		net  Network
		code string
	}{
		{"unknown mode", Network{Mode: "tunnel"}, UnsupportedNetworkMode},
		{"proxy without endpoint", Network{Mode: NetworkProxyOnly}, UnsupportedNetworkGrant},
		{"direct sctp", Network{Mode: NetworkDirectIP, DirectIPPermits: []DirectIPPermit{{Protocol: "sctp", Port: 53}}}, UnsupportedNetworkGrant},
		{"relative socket", Network{Mode: NetworkDeny, SocketGrants: []SocketGrant{{Path: "run/x.sock", FD: SocketReferenceFD}}}, UnsupportedNetworkGrant},
		{"unknown delegated grant", Network{Mode: NetworkDeny, SocketGrants: []SocketGrant{{Path: "/run/x.sock", FD: SocketReferenceFD, Delegated: "container_engine"}}}, UnsupportedNetworkGrant},
	}
	for _, tc := range cases {
		err := Plan{Version: PlanVersion, Network: tc.net}.Validate()
		var unsupported *Unsupported
		if !errors.As(err, &unsupported) || unsupported.Code != tc.code {
			t.Errorf("%s: err = %v, want code %s", tc.name, err, tc.code)
		}
		if err != nil && err.Error() == "" {
			t.Errorf("%s: empty message", tc.name)
		}
	}
	if err := (Plan{Version: PlanVersion, Network: Network{Mode: NetworkDeny}}).Validate(); err != nil {
		t.Fatalf("deny plan refused: %v", err)
	}
	for _, n := range []Network{
		{Mode: NetworkProxyOnly, ProxyAddr: "127.0.0.1:1", LoopbackConnect: true, LoopbackConnectPorts: []uint16{5432}},
		{Mode: NetworkDeny, Listen: true, ListenPorts: []uint16{3000}, SocketGrants: []SocketGrant{{Path: "/run/x.sock", FD: SocketReferenceFD}}},
		{Mode: NetworkDirectIP, DirectIPPermits: []DirectIPPermit{{Protocol: "tcp", Port: 443}}},
		{Mode: NetworkDirectIP, DirectIPPermits: []DirectIPPermit{{Protocol: "tcp", Port: 443}, {Protocol: "udp", Port: 443}}},
		{Mode: NetworkDirectIP},
	} {
		if err := (Plan{Version: PlanVersion, Network: n}).Validate(); err != nil {
			t.Fatalf("plan %+v refused: %v", n, err)
		}
	}
	if err := (Plan{Version: 0, Network: Network{Mode: NetworkDeny}}).Validate(); err == nil {
		t.Fatal("version 0 validated")
	}
}

func TestSessionSocketPlanRequiresAnAbsoluteRootAndDedicatedDescriptor(t *testing.T) {
	for _, root := range []string{"/", "relative", "/tmp/../scratch", "/scratch/", "/scratch/\x00entry"} {
		plan := Plan{Version: PlanVersion, Network: Network{Mode: NetworkDeny, SessionSocketRoot: root}}
		if err := plan.Validate(); err == nil {
			t.Errorf("accepted session root %q", root)
		}
	}
	network := Network{Mode: NetworkDeny, SessionSocketRoot: "/scratch/one", SocketGrants: []SocketGrant{{Path: "/run/service", FD: SocketReferenceFD + 1}}}
	if err := (Plan{Version: PlanVersion, Network: network}).Validate(); err == nil {
		t.Fatal("session channel overlaps a socket reference")
	}
	network.SocketGrants[0].FD = SocketReferenceFD
	testutil.FailErr(t, "validate socket reference", (Plan{Version: PlanVersion, Network: network}).Validate())
}

func TestReviewedSocketDirectoriesRequireWriteAuthorityAndSessionCustody(t *testing.T) {
	const folder = "/ordinary/reviewed"
	plan := Plan{
		Version: PlanVersion,
		Network: Network{Mode: NetworkDeny, SessionSocketRoot: "/scratch/one", ReviewedSocketRoots: []string{folder}},
	}
	if err := plan.Validate(); err == nil {
		t.Fatal("socket directory was admitted without a write root")
	}
	plan.Filesystem.WriteRoots = []string{folder}
	testutil.FailErr(t, "validate reviewed socket directory", plan.Validate())
	plan.Network.SessionSocketRoot = ""
	if err := plan.Validate(); err == nil {
		t.Fatal("socket directory was admitted without live session custody")
	}
}
