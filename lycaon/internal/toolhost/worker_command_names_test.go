package toolhost

import (
	"context"
	"encoding/base64"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type pathEvidence struct {
	hitl.ApprovalGate
	reviews, files []string
}

func (p *pathEvidence) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult,error) {
	p.files = append(p.files, fmt.Sprintf("files=%q resolved=%q", action.Invocation.Files, action.Invocation.ResolvedFiles))
	for _, change := range action.Mutations.FileChanges {
		p.reviews = append(p.reviews, change.Path)
	}
	return p.ApprovalGate.Evaluate(ctx,action)
}

type activeWorker struct{ task *api.WorkerTask }

func (w activeWorker) Get(id string) (*api.WorkerTask, bool) { return w.task, w.task.ID == id }
func (w activeWorker) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := w.Get(id)
	return task, found, nil
}

func TestWorkerCommandNames(t *testing.T) {
	for _, cwd := range []string{"", "sub ", "sub"} {
		for _, tt := range []struct{ key, command, name, before, after string }{
			{"trailing", "printf data > 'z '", "z ", "", "data"},
			{"leading", "printf data >> ' z'", " z", "x", "xdata"},
			{"space", "printf ok 2> ' '", " ", "", ""},
			{"input", "cat < 'z '", "z ", "from file", "from file"},
			{"plain", "printf data > 'plain'", "plain", "", "data"},
		} {
			t.Run(fmt.Sprintf("%s-%d", tt.key,len(cwd)),func(t *testing.T) {
				f := newOutputDeliveryFixture(t)
				branch := t.TempDir()
				calls := call.NewSQLManager(f.Database, call.StoreSessionLookup{Get: func(context.Context,string)(string,error){return f.Dir,nil}})
				coordinator := workerworkspace.New(nil,nil,nil)
				t.Cleanup(coordinator.Close)
				coordinator.SetCalls(calls)
				coordinator.SetTasks(activeWorker{&api.WorkerTask{ID:"job",Status:api.WorkerStatusRunning,Scope:&api.TaskScope{Mode:api.TaskScopeModeWrite}}})
				store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(),"approvals.yaml"))
				testutil.FailErr(t,"approval policy",err)
				gate := &pathEvidence{ApprovalGate:settings.NewRuleApprovalGate(store,settingstest.EmptySources())}
				exec := f.Runtime.Executor
				exec.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary),gate))
				exec.Approvals.SetCheckpointManager(t.Context(),nil,gate)
				defer func(){testutil.FailErr(t,"release approval resolver",exec.Approvals.ReleaseEgressResolver(t.Context()))}()
				f.Context = func(_ string, tc *tools.ToolContext) {
					tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "job"
					tc.Identity.HandoffSessionID,tc.Identity.HandoffAgentID = f.Session,"job"
					tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = branch, testutil.CompleteBranchWorkspace{}
					tc.Source.WorkerCoord = coordinator

				}
				args := map[string]any{"command":tt.command}
				if cwd!="" {args["cwd"]=cwd}
				dir := filepath.Join(branch,cwd)
				for _, name := range []string{"","sub","sub "} {
					d := filepath.Join(branch,name)
					testutil.FailErr(t,"make directory",os.MkdirAll(d,0755))
					testutil.FailErr(t,"seed sibling",os.WriteFile(filepath.Join(d,"z"),[]byte("original"),0644))
					if name!=cwd {testutil.FailErr(t,"seed wrong cwd",os.WriteFile(filepath.Join(d,tt.name),[]byte("other"),0644))}
				}
				dest := filepath.Join(dir,tt.name)
				if tt.before!="" {testutil.FailErr(t,"seed file",os.WriteFile(dest,[]byte(tt.before),0644))}
				raw,err := f.CallArgs(t,t.Context(),args)
				if err!=nil { t.Fatalf("%s cwd=%q: %v",tt.command,cwd,err) }
				result := decodeProgramOutcome(t, raw)
				body,readErr := os.ReadFile(dest)
				touches := coordinator.Touches.Paths("job")
				active,lookupErr := calls.ListActiveReservations(t.Context(),f.Session)
				testutil.FailErr(t,"get reservations",lookupErr)
				var reservations []string
				for _,a := range active {reservations=append(reservations,a.Path)}
				for _,name:= range []string{"","sub","sub "}{
					d:=filepath.Join(branch,name)
					if b,e:=os.ReadFile(filepath.Join(d,"z"));e!=nil||string(b)!="original"{t.Errorf("cwd=%q sibling z in %q is %q (%v)",cwd,name,b,e)}
					if name!=cwd {if b,e:=os.ReadFile(filepath.Join(d,tt.name));e!=nil||string(b)!="other"{t.Errorf("cwd=%q sibling in %q is %q (%v)",cwd,name,b,e)}}
				}
				reviews:=gate.reviews
				ok:=readErr==nil && string(body)==tt.after && result.Status==0
				if tt.key=="input" { ok=ok&&result.Stdout==tt.before } else {
					rel:=filepath.Join(cwd,tt.name)
					ok=ok&&len(touches)==1&&touches[0]==rel&&len(reservations)==1&&reservations[0]==rel&&len(reviews)==1&&strings.HasPrefix(reviews[0],dest+"=>")
				}
				if !ok {t.Errorf("cmd=%q cwd=%q status=%d stdout=%q stderr=%q got=%q read=%v touches=%q reservations=%q reviews=%q action=%q",tt.command,cwd,result.Status,result.Stdout,result.Stderr,body,readErr,touches,reservations,reviews,gate.files)}
			})
		}
	}
}


func TestFullSnapshotEntry(t *testing.T) {
	f := newOutputDeliveryFixture(t)
	cmd := &command.CommandTool{Runner:hostcmd.NewRunner(), Boundary:f.Boundary, Background:f.Background, Programs:f.Runtime}
	testutil.FailErr(t, "register", f.Runtime.Registry.Register("command",cmd.Run))
store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(),"approvals.yaml"))
				testutil.FailErr(t,"approval policy",err)
				gate := &pathEvidence{ApprovalGate:settings.NewRuleApprovalGate(store,settingstest.EmptySources())}
				exec := f.Runtime.Executor
				exec.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Runtime.Boundary),gate))
				exec.Approvals.SetCheckpointManager(t.Context(),nil,gate)
				defer func(){testutil.FailErr(t,"release approval resolver",exec.Approvals.ReleaseEgressResolver(t.Context()))}()
				
	root := f.Dir
	cwd := "sub "
	for _,name := range []string{"sub","sub "} {
		d:=filepath.Join(root,name)
		testutil.FailErr(t,"mkdir",os.Mkdir(d,0755))
		testutil.FailErr(t,"seed destination",os.WriteFile(filepath.Join(d,"marker"),[]byte("original"),0644))
		testutil.FailErr(t,"seed input",os.WriteFile(filepath.Join(d,"input"),[]byte(name+"-input"),0644))
	}
	png,_:=base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	testutil.FailErr(t,"png",os.WriteFile(filepath.Join(root,"pic.png"),png,0644))
	testutil.FailErr(t,"script",os.WriteFile(filepath.Join(root,"capture.sh"),[]byte("pwd\ncat\ncp ../pic.png \"$APP_SNAPSHOT\"\n"),0755))
	args:=map[string]any{"command":"/bin/sh ../capture.sh < input > marker","snapshot_capture":map[string]any{},"cwd":cwd}
	raw, err:=f.Invoke(t,t.Context(),"command",args,func(ctx context.Context,args map[string]any,tc tools.ToolContext)(string,error){
		tc.Turn.TurnOfferedToolBindings = map[string]string{"command":""}
		return f.Runtime.Executor.Invoke(ctx,"command",args,tc)
	})
	for _,name:= range []string{"sub","sub "}{
		body,e:=os.ReadFile(filepath.Join(root,name,"marker"))
		want:="original"
		if name==cwd { want=filepath.Join(root,cwd)+"\n"+cwd+"-input"}
		if e!=nil||string(body)!=want||err!=nil { t.Errorf("cwd=%q at %q bytes=%q read=%v run=%v approval=%q reviews=%q result=%q",cwd,name,body,e,err,gate.files,gate.reviews,raw) }
	}
}
