package privategit

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func blobName(content string) string {
	sum := sha1.Sum(fmt.Appendf(nil, "blob %d\x00%s", len(content), content))
	return hex.EncodeToString(sum[:])
}

func (h *hostileRepo) writeLoose(name, content string) {
	h.t.Helper()
	var raw bytes.Buffer
	w := zlib.NewWriter(&raw)
	_, err := fmt.Fprintf(w, "blob %d\x00%s", len(content), content)
	testutil.FailErr(h.t, "compress", errors.Join(err, w.Close()))
	h.write("objects/"+name[:2]+"/"+name[2:], raw.String())
}

// writeRenamedPack adds a pack holding content whose index calls it name.
func (h *hostileRepo) writeRenamedPack(name, content string) {
	h.t.Helper()
	scratch := h.t.TempDir()
	gittest.Init(h.t, scratch)
	file := filepath.Join(scratch, "content")
	testutil.FailErr(h.t, "write", os.WriteFile(file, []byte(content), 0o644))
	gittest.Run(h.t, scratch, "hash-object", "-w", file)
	gittest.Run(h.t, scratch, "-c", "gc.auto=0", "repack", "-a", "-d", "-q", "--keep-unreachable")
	packs, err := filepath.Glob(filepath.Join(scratch, ".git", "objects", "pack", "pack-*.pack"))
	if err != nil || len(packs) != 1 {
		h.t.Fatalf("packs %v, %v", packs, err)
	}
	pack, err := os.ReadFile(packs[0])
	testutil.FailErr(h.t, "read pack", err)
	idx, err := os.ReadFile(strings.TrimSuffix(packs[0], ".pack") + ".idx")
	testutil.FailErr(h.t, "read index", err)

	const header, fanout = 8, 256 * 4
	target, err := hex.DecodeString(name)
	testutil.FailErr(h.t, "decode name", err)
	for i := range 256 {
		var count uint32
		if i >= int(target[0]) {
			count = 1
		}
		binary.BigEndian.PutUint32(idx[header+4*i:], count)
	}
	copy(idx[header+fanout:], target)
	sum := sha1.Sum(idx[:len(idx)-sha1.Size])
	copy(idx[len(idx)-sha1.Size:], sum[:])

	base := "objects/pack/" + strings.TrimSuffix(filepath.Base(packs[0]), ".pack")
	h.write(base+".pack", string(pack))
	h.write(base+".idx", string(idx))
	if got := h.run("cat-file", "blob", name); got != content {
		h.t.Fatalf("the worker's own Git reads %q under the wrong name", got)
	}
}

// second gives another worker a view of the same project and store.
func (h *hostileRepo) second() *hostileRepo {
	h.t.Helper()
	other := &hostileRepo{t: h.t, mgr: h.mgr, viewID: "view-second", trunk: h.trunk}
	other.mount(h.trunk)
	testutil.FailErr(h.t, "second worker's first operation", other.operation(gitexec.AgentEntry(h.t.Context())))
	other.git = privateGitDirUnder(h.mgr.cfg.BackingDir, other.viewID, ".")
	return other
}

// What one worker keeps under a name never decides what another worker reads there.
func TestAWorkerCannotChangeWhatAnotherReads(t *testing.T) {
	const expected, planted = "what the second worker writes", "what the first worker planted"
	name := blobName(expected)
	for how, plant := range map[string]func(*hostileRepo){
		"a loose object": func(h *hostileRepo) { h.writeLoose(name, planted) },
		"a pack's index": func(h *hostileRepo) { h.writeRenamedPack(name, planted) },
	} {
		t.Run(how, func(t *testing.T) {
			first := newHostileRepo(t)
			second := first.second()
			plant(first)
			importErr := first.operation(gitexec.AgentEntry(t.Context()))

			file := filepath.Join(t.TempDir(), "content")
			testutil.FailErr(t, "write", os.WriteFile(file, []byte(expected), 0o644))
			if got := second.run("hash-object", "-w", file); got != name {
				t.Fatalf("the second worker's object is %s, want %s", got, name)
			}
			if got := second.run("cat-file", "blob", name); got != expected {
				t.Fatalf("the second worker reads %q; the first worker's import: %v", got, importErr)
			}
		})
	}
}

func TestOneMisnamedObjectRefusesTheWholeImport(t *testing.T) {
	h := newHostileRepo(t)
	const good = "good"
	wrong := blobName("something else")
	h.writeLoose(blobName(good), good)
	h.writeLoose(wrong, "wrong")
	err := h.operation(gitexec.AgentEntry(t.Context()))
	if !errors.Is(err, ErrMisnamedObject) || !strings.Contains(err.Error(), wrong) || !strings.Contains(err.Error(), h.viewID) {
		t.Fatalf("import with a misnamed object: %v", err)
	}
	for _, oid := range []string{blobName(good), wrong, h.head} {
		if storeHasObjectOnDisk(h.mgr.store, oid) {
			t.Errorf("the refused import left %s in the store", oid)
		}
	}
}

func TestAWorkersPacksAreKeptUnderTheirChecksum(t *testing.T) {
	h := newHostileRepo(t)
	h.run("repack", "-a", "-d", "-q", "-l")
	packs, err := filepath.Glob(filepath.Join(h.git, "objects", "pack", "pack-*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("packs %v, %v", packs, err)
	}
	for _, ext := range []string{".pack", ".idx"} {
		from := strings.TrimSuffix(packs[0], ".pack") + ext
		testutil.FailErr(t, "rename pack", os.Rename(from, filepath.Join(filepath.Dir(from), "pack-named-by-the-worker"+ext)))
	}
	for range 2 {
		testutil.FailErr(t, "operation", h.operation(gitexec.AgentEntry(t.Context())))
	}
	if !storeHasObjectOnDisk(h.mgr.store, h.head) {
		t.Fatal("the worker's packed commit was not kept")
	}
	if _, err := os.Stat(filepath.Join(h.mgr.store.ObjectsDir(), "pack", filepath.Base(packs[0]))); err != nil {
		t.Fatalf("the pack is not kept under its checksum: %v", err)
	}
}

func TestMisnamedLooseObjectCannotShadowPackedObject(t *testing.T) {
	h := newHostileRepo(t)
	h.run("repack", "-a", "-d", "-q", "-l")
	testutil.FailErr(t, "import packed commit", h.operation(gitexec.AgentEntry(t.Context())))
	loosePath := filepath.Join(h.mgr.store.ObjectsDir(), h.head[:2], h.head[2:])
	if _, err := os.Stat(loosePath); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be packed only, not loose: %v", h.head, err)
	}
	// Plant a misnamed loose object under the already-packed OID and bump HEAD so retain runs.
	h.writeLoose(h.head, "planted content under packed oid")
	h.run("update-ref", "HEAD", h.commit("bump", h.head))
	err := h.operation(gitexec.AgentEntry(t.Context()))
	if !errors.Is(err, ErrMisnamedObject) || causeOf(err) != CauseCheckFailed {
		t.Fatalf("misnamed loose object shadowing packed oid: cause=%q err=%v", causeOf(err), err)
	}
	if _, statErr := os.Stat(loosePath); !os.IsNotExist(statErr) {
		t.Fatalf("refused import left misnamed loose object in store: %v", statErr)
	}
}
