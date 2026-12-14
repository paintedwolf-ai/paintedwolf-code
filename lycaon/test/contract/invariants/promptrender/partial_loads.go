package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// Keep one stock transition per independently loadable tool and recipient
// class. Prefer the widest choice of peers to catch accidental co-loading.
type partialLoad struct {
	index int
	peers []string
}

type partialLoads map[string]partialLoad

func (cases partialLoads) consider(i int, auth hoststate.TurnAuthority) {
	peers := auth.Reader.Requestable()
	if len(peers) < 2 || !slices.Contains(auth.Offered, "request_tools") {
		return
	}
	for _, name := range peers {
		if len(cases[name].peers) < len(peers) {
			cases[name] = partialLoad{i, peers}
		}
	}
}

func (c partialLoad) check(id, tool string, auth hoststate.TurnAuthority) error {
	return checkTransition(id, tool, c.peers, auth.Offered, auth.Reader.Requestable())
}

// The previous request defines the expected delta independently of the
// reader built after activation.
func checkTransition(id, tool string, before, offered, deferred []string) error {
	for _, name := range before {
		if slices.Contains(offered, name) != (name == tool) || slices.Contains(deferred, name) != (name != tool) {
			return fmt.Errorf("%s: loading %s changed reach incorrectly for %s (offered %v, deferred %v)", id, tool, name, offered, deferred)
		}
	}
	return nil
}

func addCoordinatorLoads(ctx context.Context, pairs []coordRep) ([]coordRep, error) {
	cases := partialLoads{}
	for i, p := range pairs {
		st := p.state
		if st.PackOverlayID == "stock" && st.SessionMode == api.SessionModeAgent && st.Posture == api.SessionPostureBuild && st.RootCount == 1 && st.Loading == hoststate.LoadingFloorOnly {
			cases.consider(i, p.auth)
		}
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no stock coordinator with a partial tool load")
	}
	for _, tool := range sortedKeys(cases) {
		c := cases[tool]
		st := pairs[c.index].state
		st.ID = strings.Replace(st.ID, "/load="+string(st.Loading)+"/", "/load="+string(hoststate.LoadingPartlyLoaded)+"/", 1) + "/loaded=" + tool
		st.Loading = hoststate.LoadingPartlyLoaded
		st.Loaded = map[string]bool{tool: true}
		auth, err := hoststate.FreezeTurnAuthority(ctx, st)
		if err != nil {
			return nil, err
		}
		if err := c.check(st.ID, tool, auth); err != nil {
			return nil, err
		}
		pairs = append(pairs, coordRep{state: st, auth: auth})
	}
	return pairs, nil
}

func addWorkerLoads(ctx context.Context, pairs []workerRep) ([]workerRep, error) {
	cases := partialLoads{}
	for i, p := range pairs {
		ws := p.ws
		if ws.Overlay.ID == "stock" && ws.ParentSessionMode == api.SessionModeAgent && ws.Posture == api.SessionPostureBuild && ws.RootCount == 1 && ws.Loading == hoststate.WorkerLoadingStickyOnly {
			cases.consider(i, p.auth)
		}
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no stock worker with a partial tool load")
	}
	for _, tool := range sortedKeys(cases) {
		c := cases[tool]
		ws, err := loadDeferredTools(ctx, pairs[c.index].ws, []string{tool})
		if err != nil {
			return nil, err
		}
		auth, err := hoststate.FreezeWorkerAuthority(ctx, ws)
		if err != nil {
			return nil, err
		}
		if err := c.check(ws.ID, tool, auth); err != nil {
			return nil, err
		}
		pairs = append(pairs, workerRep{ws: ws, auth: auth})
	}
	return pairs, nil
}
