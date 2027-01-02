package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldFixture is a chat with several databases and one program that changed
// all of them.
type heldFixture struct {
	*stageFixture
	databases []*stageFixture
	stages    []shell.Staging
	prepared  []*shell.PreparedStagedPublish
	requests  []shell.PublishStagedRequest
}

// newHeldFixture saves one row in every database but the last of several,
// which has no file yet, and stages one more row in each.
func newHeldFixture(t *testing.T, count int) *heldFixture {
	t.Helper()
	base := newStageFixture(t)
	fx := &heldFixture{stageFixture: base}
	for i := 1; i < count; i++ {
		base.reg.inv.Roots = append(base.reg.inv.Roots, Root{ID: fmt.Sprintf("root-%d", i), Label: fmt.Sprintf("lib%d", i), Authority: "v1", Visible: true})
	}
	frame, err := base.d.Capture(t.Context(), base.reg, base.reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := frame.StoredBroker(filepath.Dir(base.operand), true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return noSource{}, noSource{}, nil
	})
	testutil.FailErr(t, "broker", err)
	base.broker = b.(*broker)
	for i, e := range frame.Entries() {
		db := *base
		db.operand, db.committed, db.ops = filepath.Join(base.broker.dir, e.Name), filepath.Join(base.private, e.Key+".sqlite"), 100*i
		fx.databases = append(fx.databases, &db)
		if i < count-1 || count == 1 {
			db.command("CREATE TABLE facts(v); INSERT INTO facts VALUES(1)")
		}
		st := db.stage(t.Context())
		r := db.connect(t.Context(), st)
		mustRun(t, r, "CREATE TABLE IF NOT EXISTS facts(v)")
		mustRun(t, r, "INSERT INTO facts VALUES(2)")
		testutil.FailErr(t, "close staged connection", r.Close())
		req := shell.PublishStagedRequest{Stage: st, Invocation: shell.Invocation{Args: []string{db.operand}, Broker: base.broker, Budget: base.budget, OperationID: "program:" + e.Key}}
		prepared, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight", err)
		fx.stages, fx.prepared, fx.requests = append(fx.stages, st), append(fx.prepared, prepared), append(fx.requests, req)
	}
	return fx
}

func (fx *heldFixture) hold() (shell.Held, map[string]string) {
	fx.t.Helper()
	held, err := fx.broker.Hold(fx.t.Context(), fx.stages)
	testutil.FailErr(fx.t, "hold", err)
	operations := map[string]string{}
	for i, req := range fx.requests {
		req.Invocation.Broker = held
		_, summary, err := shell.CommitStaged(fx.t.Context(), req, fx.prepared[i])
		testutil.FailErr(fx.t, "prepare image", err)
		operations[summary.RootID] = req.Invocation.OperationID
	}
	return held, operations
}

// rows counts the facts each database shows to the next command.
func (fx *heldFixture) rows() []string {
	fx.t.Helper()
	var out []string
	for _, db := range fx.databases {
		shown := db.command("SELECT count(*) FROM main.sqlite_schema WHERE name='facts'")
		if shown == "1\n" {
			shown = db.command("SELECT count(*) FROM facts")
		}
		out = append(out, shown)
	}
	return out
}

func (fx *heldFixture) sidecars() []string {
	fx.t.Helper()
	found, err := filepath.Glob(filepath.Join(fx.private, "*-journal"))
	testutil.FailErr(fx.t, "list journals", err)
	return found
}

func repeated(value string, n int, last string) []string {
	return append(slices.Repeat([]string{value}, n-1), last)
}

func TestPreparedImagesChangeNoDatabaseUntilTheyArePlaced(t *testing.T) {
	const count = 3
	fx := newHeldFixture(t, count)
	held, operations := fx.hold()
	if got, want := fx.rows(), repeated("1\n", count, "0\n"); !slices.Equal(got, want) {
		t.Fatalf("a prepared image is visible: %q, want %q", got, want)
	}
	images, err := held.Seal(t.Context(), operations)
	testutil.FailErr(t, "seal", err)
	if len(images) != count || images[0].RootID > images[1].RootID || images[1].RootID > images[2].RootID {
		t.Fatalf("images are not in key order: %+v", images)
	}
	for _, image := range images {
		testutil.FailErr(t, "place", held.Place(t.Context(), image))
	}
	held.Release(t.Context())
	if got, want := fx.rows(), repeated("2\n", count, "1\n"); !slices.Equal(got, want) {
		t.Fatalf("placed databases show %q, want %q", got, want)
	}
	for _, st := range fx.stages {
		testutil.FailErr(t, "close stage", st.Close())
	}
	left, err := os.ReadDir(filepath.Join(fx.private, stagedDir))
	testutil.FailErr(t, "read images", err)
	if journals := fx.sidecars(); len(left) != 0 || len(journals) != 0 || fx.d.usage.reserved != 0 || fx.d.usage.stagedTotal != 0 {
		t.Fatalf("left images %v, journals %v, usage %+v", left, journals, fx.d.usage)
	}
	total := fx.d.usage.total
	testutil.FailErr(t, "audit", fx.d.audit(t.Context()))
	if total != fx.d.usage.total {
		t.Fatalf("charged %d bytes, the files hold %d", total, fx.d.usage.total)
	}
}

// A program that saves several databases together is a writer like any other:
// it interrupts the background reads in its way, and its commits are told once
// it has let go of them, each once.
func TestPlacedImagesInterruptBackgroundReadsAndAreTold(t *testing.T) {
	const count = 3
	for _, placed := range []bool{true, false} {
		fx := newHeldFixture(t, count)
		var told []string
		fx.d.OnCommit(func(c Commit) { told = append(told, c.Database) })
		reading, release, err := fx.broker.frame.Observe(t.Context(), fx.stages[0].(*Stage).entry)
		testutil.FailErr(t, "observe", err)
		context.AfterFunc(reading, release)
		held, operations := fx.hold()
		if !errors.Is(context.Cause(reading), ErrBusy) {
			t.Fatalf("background read beside a writer: %v", context.Cause(reading))
		}
		images, err := held.Seal(t.Context(), operations)
		testutil.FailErr(t, "seal", err)
		var want []string
		for _, image := range images {
			if placed {
				testutil.FailErr(t, "place", held.Place(t.Context(), image))
				want = append(want, image.RootID)
			}
		}
		if len(told) != 0 {
			t.Fatal("commit told while its writer still held the database")
		}
		held.Release(t.Context())
		slices.Sort(told)
		if !slices.Equal(told, want) {
			t.Fatalf("placed = %t: told %v, want %v", placed, told, want)
		}
	}
}

func TestOtherWorkIsNoticedBeforeAnyDatabaseChanges(t *testing.T) {
	const count = 3
	for name, occupy := range map[string]func(*heldFixture) func(){
		"a writer": func(fx *heldFixture) func() {
			free, err := fx.d.acquire(fx.t.Context(), fx.stages[1].(*Stage).entry.Key)
			testutil.FailErr(fx.t, "take the writer", err)
			return free
		},
		"a reader": func(fx *heldFixture) func() {
			r, err := shell.OpenReader(fx.t.Context(), shell.Invocation{Args: []string{fx.databases[0].operand}, Broker: fx.broker, Budget: fx.budget})
			testutil.FailErr(fx.t, "open reader", err)
			c, err := r.Execute("SELECT v FROM facts UNION ALL SELECT 3", shell.Parameters{})
			testutil.FailErr(fx.t, "query", err)
			_, err = c.Next()
			testutil.FailErr(fx.t, "read one row", err)
			return func() {
				testutil.FailErr(fx.t, "close cursor", c.Close())
				testutil.FailErr(fx.t, "close reader", r.Close())
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newHeldFixture(t, count)
			free := occupy(fx)
			held, err := fx.broker.Hold(t.Context(), fx.stages)
			if err == nil {
				held.Release(t.Context())
				var operations map[string]string
				held, operations = fx.hold()
				_, err = held.Seal(t.Context(), operations)
				held.Release(t.Context())
			}
			if !errors.Is(err, ErrBusy) {
				t.Fatalf("other work gave %v", err)
			}
			free()
			if got, want := fx.rows(), repeated("1\n", count, "0\n"); !slices.Equal(got, want) || fx.d.usage.reserved != 0 || len(fx.sidecars()) != 0 {
				t.Fatalf("databases show %q, want %q; reserved %d", got, want, fx.d.usage.reserved)
			}
		})
	}
}

// waitingImages is the record of a program that stopped after its decision.
type waitingImages struct{ images []shell.PreparedImage }

func (w *waitingImages) Waiting(_ context.Context, image string) (bool, error) {
	return slices.ContainsFunc(w.images, func(i shell.PreparedImage) bool { return i.Image == image }), nil
}

func (w *waitingImages) Finish(ctx context.Context, _, key string, databases Placer) error {
	i := slices.IndexFunc(w.images, func(i shell.PreparedImage) bool { return i.RootID == key })
	if i < 0 {
		return nil
	}
	image := w.images[i]
	if err := databases.PlaceDecided(ctx, image); err != nil {
		return err
	}
	w.images = slices.Delete(w.images, i, i+1)
	return databases.DropImage(image)
}

// reopen is the chat after its engine has stopped and started again.
func (fx *heldFixture) reopen(decisions Decisions) {
	fx.t.Helper()
	for _, st := range fx.stages {
		testutil.FailErr(fx.t, "close stage", st.Close())
	}
	d := NewDirectory(fx.private, nil)
	d.Decide(decisions)
	fx.t.Cleanup(func() { testutil.FailErr(fx.t, "close directory", d.Close()) })
	frame, err := d.Capture(fx.t.Context(), fx.reg, fx.reg.inv.Scope)
	testutil.FailErr(fx.t, "capture again", err)
	b, err := frame.StoredBroker(fx.broker.dir, true, fx.broker.acquire)
	testutil.FailErr(fx.t, "broker again", err)
	fx.d = d
	for _, db := range fx.databases {
		db.d, db.broker = d, b.(*broker)
	}
}

func TestDecidedChangesArePlacedBeforeADatabaseIsRead(t *testing.T) {
	const count = 3
	for placed := range count + 1 {
		t.Run(fmt.Sprintf("stopped after %d", placed), func(t *testing.T) {
			fx := newHeldFixture(t, count)
			held, operations := fx.hold()
			images, err := held.Seal(t.Context(), operations)
			testutil.FailErr(t, "seal", err)
			for _, image := range images[:placed] {
				testutil.FailErr(t, "place", held.Place(t.Context(), image))
			}
			record := &waitingImages{images: slices.Clone(images)}
			fx.d.Decide(record)
			held.Release(t.Context())
			fx.reopen(record)
			told := 0
			fx.d.OnCommit(func(Commit) { told++ })
			if got, want := fx.rows(), repeated("2\n", count, "1\n"); !slices.Equal(got, want) || len(record.images) != 0 {
				t.Fatalf("databases show %q, want %q; still waiting %v", got, want, record.images)
			}
			if told != count-placed {
				t.Fatalf("%d of %d late changes were told", told, count-placed)
			}
		})
	}
}

func TestADecidedChangeNeverReplacesAnotherDatabase(t *testing.T) {
	for name, replace := range map[string]func(*heldFixture, shell.PreparedImage){
		"image gone": func(fx *heldFixture, image shell.PreparedImage) {
			testutil.FailErr(fx.t, "remove image", os.Remove(fx.d.imagePath(image.Image)))
		},
		"database gone": func(fx *heldFixture, _ shell.PreparedImage) {
			testutil.FailErr(fx.t, "remove database", os.Remove(fx.databases[0].committed))
		},
		"database changed": func(fx *heldFixture, _ shell.PreparedImage) {
			fx.databases[0].command("INSERT INTO facts VALUES(7)")
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newHeldFixture(t, 1)
			held, operations := fx.hold()
			images, err := held.Seal(t.Context(), operations)
			testutil.FailErr(t, "seal", err)
			record := &waitingImages{images: images}
			fx.d.Decide(record)
			held.Release(t.Context())
			replace(fx, images[0])
			before, _ := os.ReadFile(fx.databases[0].committed)
			fx.reopen(record)
			if err := fx.d.PlaceDecided(t.Context(), images[0]); !errors.Is(err, shell.ErrReplaced) {
				t.Fatalf("placing gave %v", err)
			}
			if after, _ := os.ReadFile(fx.databases[0].committed); !slices.Equal(before, after) {
				t.Fatal("placing changed the database")
			}
		})
	}
}
