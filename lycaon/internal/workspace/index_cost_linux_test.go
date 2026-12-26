package workspace

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func TestIndexCost(t *testing.T) {
	for _, shape := range []string{"mounted", "many", "large", "project"} {
		t.Run(shape, func(t *testing.T) {
			source := t.TempDir()
			count, size := 10000, 512
			switch shape {
			case "large": count, size = 16, 16 << 20
			case "mounted": count, size = 128, 64 << 10
			case "project":
				count = 0
				base := filepath.Dir(testpath.ModuleRoot())
				err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
					if err != nil { return err }
					rel, err := filepath.Rel(base, path)
					if err != nil { return err }
					if entry.IsDir() {
						if entry.Name() == ".git" || entry.Name() == "node_modules" || rel == "lycaon-den/src-tauri/engine-root" { return filepath.SkipDir }
						return os.MkdirAll(filepath.Join(source, rel), 0755)
					}
					if entry.Name() == ".git" || !entry.Type().IsRegular() { return nil }
					b, err := os.ReadFile(path)
					if err != nil { return err }
					return os.WriteFile(filepath.Join(source, rel), b, 0644)
				})
				testutil.FailErr(t, "copy checkout", err)
			}
			data := make([]byte, size)
			for n:=0; n<count; n++ {
				copy(data, fmt.Sprintf("%08d",n))
				testutil.FailErr(t,"write sample",os.WriteFile(filepath.Join(source,fmt.Sprintf("file-%d",n)),data,0644))
			}
			gittest.Init(t, source)
			gittest.Run(t,source,"add","-A")
			gittest.Run(t,source,"commit","-q","-m","input")
			selector := platform.NewSelector(platform.Config{})
			selector.BudgetFor = func(c adapter.BudgetClass) adapter.BudgetFact {return adapter.BudgetFact{Class:c, Limit:1<<34,EntryCost:1}}
			if shape=="mounted" {
				admissiontest.Enable(t)
				selector=HostSelector()
				selector.BudgetFor=adaptertest.ZeroBudget
			}
			ioCounts:=func()(int64,int64){
				raw,err:=os.ReadFile("/proc/self/io")
				testutil.FailErr(t,"measure reads",err)
				var reads,disk int64
				for _,line:=range strings.Split(string(raw),"\n"){
					fmt.Sscanf(line,"rchar: %d",&reads)
					fmt.Sscanf(line,"read_bytes: %d",&disk)
				}
				return reads,disk
			}
			for run:=1;run<=2;run++ {
				measure:=func(stage string,fn func()){
					a,b:=ioCounts()
					start:=time.Now()
					fn()
					d:=time.Since(start)
					x,y:=ioCounts()
					t.Logf("COST %s %d %s us=%d rchar=%d storage=%d", shape,run,stage,d.Microseconds(),x-a,y-b)
				}
				state:=t.TempDir()
				t.Setenv("LYCAON_CONFIG_DIR",state)
				branches:=filepath.Join(state,"worker-branches")
				mgr:=newMaterializedManager(t,branches,selector,nil)
				if shape=="mounted" {
					priv,err:=OpenPrivateGit(branches)
					testutil.FailErr(t,"open Git",err)
					mgr=NewManager(branches,selector,Filesystem{}).WithPrivateGit(priv)
				}
				id:=fmt.Sprintf("index-%s-%d",shape,run)
				var binding *Binding
				measure("start",func(){
					var err error
					binding,err=mgr.CreateWorkerWorkspace(t.Context(),source,id)
					testutil.FailErr(t,"create",err)
				})
				t.Logf("COST %s adapter=%s top_dirs=%d",shape,binding.Selection.AdapterID,strings.Count(gittest.Run(t,source,"ls-tree","-d","HEAD"),"\n"))
				root:=binding.Root
				probe:="file-0"
				if shape=="project" {probe="Taskfile.yml"}
				status:=func(){
					dir,finish,managed,err:=privategit.PrepareManagerViewOperation(t.Context(),mgr.privateGit,root,id)
					testutil.FailErr(t,"prepare",err)
					if !managed {t.Fatal("worker unmanaged")}
					defer func(){testutil.FailErr(t,"finish",finish())}()
					fd,werr:=syscall.InotifyInit1(syscall.IN_NONBLOCK|syscall.IN_CLOEXEC)
					testutil.FailErr(t,"watch",werr)
					defer syscall.Close(fd)
					_,werr=syscall.InotifyAddWatch(fd,filepath.Join(dir,probe),syscall.IN_ACCESS)
					testutil.FailErr(t,"watch file",werr)
					if s:=gittest.Run(t,dir,"status","--porcelain"); s!="" {t.Fatalf("status: %.160s",s)}
					var buf [4096]byte
					n,werr:=syscall.Read(fd,buf[:])
					if werr!=nil && werr!=syscall.EAGAIN {t.Fatal(werr)}
					t.Logf("COST %s access=%t",shape,n>0)
				}
				measure("first",status)
				measure("second",status)
				if shape!="mounted" {
					releaseBranchClaimState(root)
					sharedBranchViews.Delete(filepath.Clean(root))
					measure("reopen",func(){
						mgr=newMaterializedManager(t,branches,selector,nil)
						_,err:=mgr.RecoverWorkerViews(t.Context())
						testutil.FailErr(t,"recover",err)
						_,_,err=materializedViewOf(t.Context(),root)
						testutil.FailErr(t,"open",err)
					})
					measure("after",status)
					measure("again",status)
				}
				testutil.FailErr(t,"release",mgr.DestroyWorkerWorkspace(t.Context(),binding))
			}
		})
	}
}
