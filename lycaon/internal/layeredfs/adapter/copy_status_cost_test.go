package adapter

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func TestCopyStatusCost(t *testing.T) {
	for _, shape := range []string{"large","many","project"} {
		t.Run(shape, func(t *testing.T) {
			source:=t.TempDir()
			count,size:=40000,512
			switch shape {
			case "large": count,size=16,16<<20
			case "project":
				count=0
				base:=filepath.Dir(testpath.ModuleRoot())
				err:=filepath.WalkDir(base,func(path string,entry fs.DirEntry,err error)error{
					if err!=nil{return err}
					rel,err:=filepath.Rel(base,path)
					if err!=nil{return err}
					if entry.IsDir(){
						if entry.Name()==".git"||entry.Name()=="node_modules"||rel=="lycaon-den/src-tauri/engine-root"{return filepath.SkipDir}
						return os.MkdirAll(filepath.Join(source,rel),0755)
					}
					if entry.Name()==".git"||!entry.Type().IsRegular(){return nil}
					b,err:=os.ReadFile(path)
					if err!=nil{return err}
					return os.WriteFile(filepath.Join(source,rel),b,0644)
				})
				testutil.FailErr(t,"copy project",err)
			}
			data:=make([]byte,size)
			for i:=0;i<count;i++{
				copy(data,fmt.Sprintf("%08d",i))
				testutil.FailErr(t,"write",os.WriteFile(filepath.Join(source,fmt.Sprintf("file-%d",i)),data,0644))
			}
			gittest.Init(t,source)
			gittest.Run(t,source,"add","-A")
			gittest.Run(t,source,"commit","-q","-m","base")
			fi,err:=os.Stat(filepath.Join(source,".git","index"))
			testutil.FailErr(t,"source index",err)
			for _,policy:=range []string{"light","refresh","full"}{
				t.Run(policy,func(t *testing.T){
					cfg:=privategit.ManagerConfig{BackingDir:t.TempDir()}
					m,err:=privategit.NewManager(cfg)
					testutil.FailErr(t,"private",err)
					a:=NewEagerCopyAdapter()
					label:="copy-"+shape+"-"+policy
					var view *PreparedView
					counts:=func()(int64,int64){
						var ru syscall.Rusage
						testutil.FailErr(t,"usage",syscall.Getrusage(syscall.RUSAGE_CHILDREN,&ru))
						if runtime.GOOS!="linux"{return 0,ru.Inblock}
						b,err:=os.ReadFile("/proc/self/io")
						testutil.FailErr(t,"measure",err)
						var r,d int64
						for _,line:=range strings.Split(string(b),"\n"){
							fmt.Sscanf(line,"rchar: %d",&r)
							fmt.Sscanf(line,"read_bytes: %d",&d)
						}
						return r,d
					}
					measure:=func(what string, fn func()){
						r,d:=counts()
						start:=time.Now()
						fn()
						elapsed:=time.Since(start)
						r2,d2:=counts()
						t.Logf("COST %s %s ms=%d rchar=%d disk_or_blocks=%d",label,what,elapsed.Milliseconds(),r2-r,d2-d)
					}
					measure("prepare",func(){
						view,err=a.Prepare(t.Context(),PrepareRequest{ViewID:label,RuntimeDir:t.TempDir(),Grants:[]RootGrant{{RootID:"repo",Label:"repo",SourcePath:source,IsPrimary:true}}})
						testutil.FailErr(t,"copy",err)
					})
					defer func(){_,_=a.Release(t.Context(),view.ViewID)}()
					t.Logf("COST %s materialize=%+v",label,view.Materialize)
					seed:=view.SeededGitRepos["repo:."].PrivateMetaDir
					index:=filepath.Join(seed,"index")
					stamp:=fi.ModTime()
					testutil.FailErr(t,"capture time",os.Chtimes(index,stamp,stamp))
					settings:=func(dir string,full bool){
						f,err:=os.OpenFile(filepath.Join(dir,"config"),os.O_WRONLY|os.O_APPEND,0)
						testutil.FailErr(t,"config",err)
						value:="minimal"
						if full{value="default"}
						_,err=fmt.Fprintf(f,"\n[core]\n checkstat = %s\n trustctime = %t\n",value,full)
						testutil.FailErr(t,"settings",err)
						testutil.FailErr(t,"close",f.Close())
					}
					if policy!="light"{settings(seed,true)}
					root:=view.PrimaryWorkPath
					measure("adopt",func(){
						testutil.FailErr(t,"adopt",m.AdoptMaterializedView(t.Context(),privategit.MaterializedViewBinding{ViewID:label,WorkerID:"worker",RootID:"repo",TrunkDir:source,WorktreeDir:root,Core:view.Core,Repos:[]privategit.SeededRepo{{RepoRel:".",PrivateGitDir:seed}}}))
					})
					if policy=="refresh"{settings(filepath.Join(root,".git"),false)}
					index=filepath.Join(root,".git","index")
					testutil.FailErr(t,"restore time",os.Chtimes(index,stamp,stamp))
					status:=func(){
						if s:=gittest.Run(t,root,"--no-optional-locks","status","--porcelain");s!=""{t.Fatalf("status %.180s",s)}
					}
					measure("first",status)
					measure("second",status)
					measure("reopen",func(){reopenCopiedIndex(t,m,cfg,label,source,root)})
					measure("again",status)
				})
			}
		})
	}
}
