package confine_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBuildSeatbeltProfileEscapesVariableSyntax(t *testing.T) {
	base := shortTempDir(t)
	allowRoot := filepath.Join(base, "allow${a b}")
	denyRoot := filepath.Join(base, "deny${HOME}")
	plainRoot := filepath.Join(base, "plain$only")
	slashRoot := filepath.Join(base, `slash\${HOME}`)
	scratchRoot := filepath.Join(base, "scratch${a b}")
	hostSock := filepath.Join(base, "sk${HOME}", "h.sock")
	grantSock := filepath.Join(base, "sk${a b}", "g.sock")

	for _, dir := range []string{allowRoot, denyRoot, plainRoot, slashRoot, scratchRoot, filepath.Dir(hostSock), filepath.Dir(grantSock)} {
		testutil.FailErr(t, "mkdir fixture dir", os.MkdirAll(dir, 0o755))
	}

	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots:            []string{allowRoot, plainRoot, slashRoot},
		ReadDenyPaths:    []string{denyRoot},
		Workspaces:       confine.WorkspaceRoots{SessionScratch: scratchRoot},
		Network:          confine.NetworkDeny,
		HostServicePaths: []string{hostSock, grantSock},
	})
	testutil.FailErr(t, "BuildSeatbeltProfile", err)

	wantSubstrings := []string{
		`allow\\${a b}`,
		`deny\\${HOME}`,
		`plain$only`,
		`slash\\\\${HOME}`,
		`scratch\\${a b}`,
		`sk\\${HOME}/h.sock`,
		`sk\\${a b}/g.sock`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(profile, want) {
			t.Errorf("Seatbelt profile missing escaped fragment %q", want)
		}
	}
	for _, forbidden := range []string{
		`allow${a b}`,
		`deny${HOME}`,
		`scratch${a b}`,
		`sk${HOME}/h.sock`,
		`sk${a b}/g.sock`,
	} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("Seatbelt profile still contains unescaped variable fragment %q", forbidden)
		}
	}
}

func TestBoundarySeatbeltDollarBracePaths(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Seatbelt SBPL variable escaping is darwin-specific")
	}
	self := requireLiveBoundary(t)
	base := shortTempDir(t)

	cases := []struct {
		name  string
		label string
	}{
		{name: "invalid_var", label: "d${a b}"},
		{name: "home_var", label: "d${HOME}"},
		{name: "plain_dollar", label: "d$plain"},
		{name: "backslash_var", label: `d\${HOME}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := filepath.Join(base, tc.name)
			allowDir := filepath.Join(caseDir, "allow-"+tc.label)
			denyDir := filepath.Join(caseDir, "deny-"+tc.label)
			outsideDir := filepath.Join(caseDir, "out-"+tc.label)
			scratchDir := filepath.Join(caseDir, "scr-"+tc.label)
			sockDir := filepath.Join(caseDir, "sk-"+tc.label)
			for _, d := range []string{allowDir, denyDir, outsideDir, scratchDir, sockDir} {
				testutil.FailErr(t, "mkdir case dir", os.MkdirAll(d, 0o755))
			}

			allowFile := filepath.Join(allowDir, "open.txt")
			denyFile := filepath.Join(denyDir, "secret.txt")
			outsideWrite := filepath.Join(outsideDir, "blocked.txt")
			allowWrite := filepath.Join(allowDir, "written.txt")
			testutil.FailErr(t, "write allow fixture", os.WriteFile(allowFile, []byte("allowed-content\n"), 0o600))
			testutil.FailErr(t, "write deny fixture", os.WriteFile(denyFile, []byte("denied-content\n"), 0o600))

			grantSock := filepath.Join(sockDir, "g.sock")
			hostSock := filepath.Join(sockDir, "h.sock")
			deniedSock := filepath.Join(sockDir, "d.sock")
			listenUnix(t, grantSock)
			listenUnix(t, hostSock)
			listenUnix(t, deniedSock)

			resolvedGrant, err := filepath.EvalSymlinks(grantSock)
			testutil.FailErr(t, "eval grant socket", err)
			liveGrant, err := captureSocketGrant(t, grantSock, resolvedGrant)
			testutil.FailErr(t, "capture grant socket", err)

			resolvedHost, err := filepath.EvalSymlinks(hostSock)
			testutil.FailErr(t, "eval host socket", err)

			c := confine.Confinement{
				Roots:            []string{allowDir},
				ReadDenyPaths:    []string{denyDir},
				Workspaces:       confine.WorkspaceRoots{SessionScratch: scratchDir},
				Network:          confine.NetworkDeny,
				SocketGrants:     []confine.SocketGrant{liveGrant},
				HostServicePaths: []string{resolvedHost},
			}

			// Allowed file reads and writes must succeed inside the root.
			code, out := confinedRun(t, self, c, "/bin/cat", allowFile)
			if code != 0 || !strings.Contains(out, "allowed-content") {
				t.Fatalf("read allowed file %s: exit=%d output=%q", allowFile, code, out)
			}
			code, out = confinedRun(t, self, c, "/bin/sh", "-c", `printf "ok" > "$1"`, "sh", allowWrite)
			if code != 0 {
				t.Fatalf("write allowed file %s: exit=%d output=%q", allowWrite, code, out)
			}

			// Denied read path must stay unreadable even when its name looks like ${HOME}.
			code, out = confinedRun(t, self, c, "/bin/cat", denyFile)
			if code == 0 {
				t.Fatalf("denied file %s was unexpectedly readable: output=%q", denyFile, out)
			}

			// Sibling directory outside write roots must stay unwritable.
			code, out = confinedRun(t, self, c, "/bin/sh", "-c", `printf "no" > "$1"`, "sh", outsideWrite)
			if code == 0 {
				t.Fatalf("outside file %s was unexpectedly writable: output=%q", outsideWrite, out)
			}

			// Granted AF_UNIX socket and host service socket must connect; ungranted sibling must fail.
			if code := unixConnectExit(t, self, c, grantSock); code != 0 {
				t.Fatalf("granted socket %s must connect: exit=%d", grantSock, code)
			}
			if code := unixConnectExit(t, self, c, hostSock); code != 0 {
				t.Fatalf("host service socket %s must connect: exit=%d", hostSock, code)
			}
			if code := unixConnectExit(t, self, c, deniedSock); code == 0 {
				t.Fatalf("ungranted socket %s must stay denied", deniedSock)
			}
		})
	}
}
