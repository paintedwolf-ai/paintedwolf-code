package toolhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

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
				var reviews []string
				f.Context = func(_ string, tc *tools.ToolContext) {
					tc.Source.SourceWorkspaceKind, tc.Identity.WorkerJobID = api.SourceWorkspaceKindWorker, "job"
					tc.Identity.HandoffSessionID,tc.Identity.HandoffAgentID = f.Session,"job"
					tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = branch, testutil.CompleteBranchWorkspace{}
					tc.Source.WorkerCoord = coordinator
					tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
						for _, c := range changes { reviews = append(reviews, c.Path+"=>"+c.Preview.Path) }
						return nil
					}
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
				ok:=readErr==nil && string(body)==tt.after && result.Status==0
				if tt.key=="input" { ok=ok&&result.Stdout==tt.before } else {
					rel:=filepath.Join(cwd,tt.name)
					ok=ok&&len(touches)==1&&touches[0]==rel&&len(reservations)==1&&reservations[0]==rel&&len(reviews)==1&&strings.HasPrefix(reviews[0],dest+"=>")
				}
				if !ok {t.Errorf("cmd=%q cwd=%q status=%d stdout=%q stderr=%q got=%q read=%v touches=%q reservations=%q reviews=%q",tt.command,cwd,result.Status,result.Stdout,result.Stderr,body,readErr,touches,reservations,reviews)}
			})
		}
	}
}
