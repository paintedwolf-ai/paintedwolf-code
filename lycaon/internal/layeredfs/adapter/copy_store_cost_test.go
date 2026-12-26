package adapter

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func TestSharedCopyStoreCost(t *testing.T) {
	for _, shape := range []string{"many","project"} {
		t.Run(shape, func(t *testing.T) {
			source:=t.TempDir()
			count,size:=40000,512
			switch shape {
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
			m,err:=privategit.NewManager(privategit.ManagerConfig{BackingDir:t.TempDir()})
			testutil.FailErr(t,"start manager",err)
			a:=NewEagerCopyAdapter()
			store:=m.Store()
			for _,state:=range []string{"empty","populated"}{
				t.Run(state,func(t *testing.T){
					label:="copy-"+shape+"-"+state
					var seedTime time.Duration
					before:=store.Metrics()
					start:=time.Now()
					view,err:=a.Prepare(t.Context(),PrepareRequest{
						ViewID:label, RuntimeDir:t.TempDir(),
						Grants:[]RootGrant{{RootID:"repo",Label:"repo",SourcePath:source,IsPrimary:true}},
						GitObjectStore:store,
						SeedGitInit:func(ctx context.Context,spec SeedGitRepoSpec)(SeedGitInitResult,error){
							timer:=time.Now()
							result,err:=defaultSeedGitInitializer(ctx,spec)
							seedTime+=time.Since(timer)
							return result,err
						},
					})
					duration:=time.Since(start)
					testutil.FailErr(t,"prepare",err)
					defer func(){_,_=a.Release(t.Context(),view.ViewID)}()
					prepared:=store.Metrics()
					t.Logf("COST %s prepare_ms=%d seed_ms=%d other_ms=%d imported=%d reused=%d",label,duration.Milliseconds(),seedTime.Milliseconds(),(duration-seedTime).Milliseconds(),prepared.ObjectsImported-before.ObjectsImported,prepared.ObjectsReused-before.ObjectsReused)
					seed:=view.SeededGitRepos["repo:."].PrivateMetaDir
					root:=view.PrimaryWorkPath
					start=time.Now()
					err=m.AdoptMaterializedView(t.Context(),privategit.MaterializedViewBinding{ViewID:label,WorkerID:"worker",RootID:"repo",TrunkDir:source,WorktreeDir:root,Core:view.Core,Repos:[]privategit.SeededRepo{{RepoRel:".",PrivateGitDir:seed}}})
					duration=time.Since(start)
					testutil.FailErr(t,"adopt",err)
					adopted:=store.Metrics()
					t.Logf("COST %s adopt_ms=%d imported=%d reused=%d",label,duration.Milliseconds(),adopted.ObjectsImported-prepared.ObjectsImported,adopted.ObjectsReused-prepared.ObjectsReused)
					start=time.Now()
					if s:=gittest.Run(t,root,"--no-optional-locks","status","--porcelain");s!=""{t.Fatalf("status %.180s",s)}
					t.Logf("COST %s status_ms=%d",label,time.Since(start).Milliseconds())
				})
			}
		})
	}
}
