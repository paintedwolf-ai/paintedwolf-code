//go:build linux

package confine

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/descriptors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox/sessionipc"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/socketref"
)

// SocketGrant is one host-approved exact AF_UNIX connect literal.
type SocketGrant struct {
	ApprovedPath   string
	ResolvedPath   string
	Binding        socketref.Binding `json:"socket_binding,omitempty,omitzero"`
	credentialRead bool
}

func prepareCredentialSocket(c Confinement) (Confinement, func(), error) {
	if !c.CredentialStore {
		return c, func() {}, nil
	}
	path, ok := ResolveCredentialStoreDBusSocket(os.LookupEnv, os.Getuid())
	if !ok {
		return c, func() {}, fmt.Errorf("OS credential-store session bus is unavailable")
	}
	lease, err := socketref.Capture(path)
	if err != nil {
		return c, func() {}, err
	}
	// Preserve explicit selectors but prevent an alias of this same retained
	// bus from selecting a raw connection under a credential read approval.
	c.SocketGrants = append([]SocketGrant(nil), c.SocketGrants...)
	found := false
	for i := range c.SocketGrants {
		if c.SocketGrants[i].Binding.SameObject(lease.Binding()) {
			c.SocketGrants[i].credentialRead = true
			found = found || c.SocketGrants[i].ResolvedPath == path
		}
	}
	if !found {
		c.SocketGrants = append(c.SocketGrants, SocketGrant{ApprovedPath: path, ResolvedPath: path, Binding: lease.Binding(), credentialRead: true})
	}
	if len(c.SocketGrants) > MaxSocketGrants {
		lease.Close()
		return c, func() {}, ErrSocketGrantCap
	}
	return c, lease.Close, nil
}

var sessionSockets sessionipc.Registry

func sessionSocketRoot(c Confinement) string {
	if c.HostExecution || c.Workspaces.SessionScratch == "" {
		return ""
	}
	if c.sessionSocketOwner.chatID == "" || c.lineage == nil || c.lineage.State() != lineage.StateLive {
		return ""
	}
	state, err := configdir.Root()
	if err != nil {
		return ""
	}
	root := filepath.Clean(c.Workspaces.SessionScratch)
	if filepath.Dir(root) != fspath.CanonicalPath(enginepaths.ScratchRootUnder(state)) {
		return ""
	}
	return root
}

func socketCommandFiles(c Confinement) ([]*os.File, func(), error) {
	grants := c.SocketGrants
	var duplicateCharge *descriptors.Lease
	files := make([]*os.File, 0, len(grants))
	closeFiles := func() {
		defer duplicateCharge.Release()
		for _, file := range files {
			_ = file.Close()
		}
	}
	if len(grants) > 0 {
		charge, ok := descriptors.Process().TryAcquire(descriptors.Transient, len(grants))
		if !ok {
			return nil, func() {}, descriptors.ErrCapacity
		}
		duplicateCharge = charge
		for _, grant := range grants {
			lease, err := grant.Binding.Acquire()
			if err != nil {
				closeFiles()
				return nil, func() {}, err
			}
			file, err := lease.Duplicate()
			lease.Close()
			if err != nil {
				closeFiles()
				return nil, func() {}, err
			}
			files = append(files, file)
		}
	}
	if root := sessionSocketRoot(c); root != "" {
		scope := sessionipc.ChatScope{
			ProjectID: c.sessionSocketOwner.projectID,
			ChatID:    c.sessionSocketOwner.chatID,
		}
		channel, err := sessionSockets.Channel(scope, root)
		if err != nil {
			closeFiles()
			return nil, func() {}, err
		}
		files = append(files, channel)
	}
	return files, closeFiles, nil
}

func appendSocketCommandFiles(extra []*os.File, files []*os.File) ([]*os.File, error) {
	if len(files) == 0 {
		return extra, nil
	}
	if len(extra)+helperProfileFD > linuxsandbox.SocketReferenceFD {
		return nil, fmt.Errorf("socket reference descriptors overlap helper control")
	}
	for len(extra)+helperProfileFD < linuxsandbox.SocketReferenceFD {
		extra = append(extra, nil)
	}
	return append(extra, files...), nil
}

// delegatedEndpoints are the endpoints whose sockets the plan marks delegated.
var delegatedEndpoints = linuxsandbox.KnownDelegatedEndpoints()

// socketPlan names each retained destination's descriptor and marks one whose
// object is a delegated service's endpoint socket. The comparison reads the
// retained object and the fixed endpoint; the grant's own name is never
// looked up again.
func socketPlan(grants []SocketGrant) []linuxsandbox.SocketGrant {
	planned := make([]linuxsandbox.SocketGrant, 0, len(grants))
	for i, grant := range grants {
		next := linuxsandbox.SocketGrant{Path: grant.ResolvedPath, FD: linuxsandbox.SocketReferenceFD + i, CredentialRead: grant.credentialRead}
		for _, endpoint := range delegatedEndpoints {
			if grant.ResolvedPath == endpoint.Path || grant.Binding.MatchesPath(endpoint.Path) {
				next.Delegated = endpoint.Service
				break
			}
		}
		planned = append(planned, next)
	}
	return planned
}
