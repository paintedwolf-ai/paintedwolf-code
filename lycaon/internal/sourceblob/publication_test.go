package sourceblob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

func TestPublicationRepairsDamagedObjects(t *testing.T) {
	for _, capture := range []string{"memory", "file"} {
		for _, damage := range []string{"truncated", "same_size", "wrong_content"} {
			t.Run(capture+"/"+damage, func(t *testing.T) {
				store := New(t.TempDir())
				body := []byte("retained source history\n")
				sha := ContentSHA(body)
				rel, _, _, err := store.Put(t.Context(), sha, body)
				testutil.FailErr(t, "seed object", err)
				path := filepath.Join(store.Root(), rel)
				encoded, err := os.ReadFile(path)
				testutil.FailErr(t, "read object", err)
				switch damage {
				case "truncated":
					encoded = encoded[:len(encoded)/2]
				case "same_size":
					encoded[len(encoded)-1] ^= 0xff
				case "wrong_content":
					encoded, err = zstdcodec.Compress(bytes.NewReader([]byte("different source history\n")))
					testutil.FailErr(t, "encode different content", err)
				}
				testutil.FailErr(t, "allow damage injection", os.Chmod(path, 0o600))
				testutil.FailErr(t, "damage object", os.WriteFile(path, encoded, 0o600))
				testutil.FailErr(t, "protect damaged object", os.Chmod(path, 0o400))
				publishObject(t, store, capture, sha, body)
				var retained bytes.Buffer
				testutil.FailErr(t, "read verified history", store.CopySHA(t.Context(), sha, &retained))
				if !bytes.Equal(retained.Bytes(), body) {
					t.Fatal("publication retained different content")
				}
				before, err := os.Stat(path)
				testutil.FailErr(t, "stat repaired object", err)
				publishObject(t, store, capture, sha, body)
				after, err := os.Stat(path)
				testutil.FailErr(t, "stat reused object", err)
				if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
					t.Fatal("publication replaced a valid object")
				}
			})
		}
	}
}

func publishObject(t *testing.T, store *Store, capture, sha string, body []byte) {
	t.Helper()
	var rel string
	var stored int64
	if capture == "memory" {
		var err error
		rel, stored, _, err = store.Put(t.Context(), sha, body)
		testutil.FailErr(t, "publish memory content", err)
	} else {
		path := filepath.Join(t.TempDir(), "source")
		testutil.FailErr(t, "write capture source", os.WriteFile(path, body, 0o600))
		result, err := store.PutFile(t.Context(), path)
		testutil.FailErr(t, "publish file content", err)
		rel, stored = result.Rel, result.Stored
		if result.SHA256 != sha {
			t.Fatal("capture changed content identity")
		}
	}
	info, err := os.Stat(filepath.Join(store.Root(), rel))
	testutil.FailErr(t, "stat published object", err)
	if stored != info.Size() {
		t.Fatal("publication reported the wrong stored size")
	}
}

func TestPublicationRefusesInvalidDestinations(t *testing.T) {
	body := []byte("retained")
	sha := ContentSHA(body)
	var absent *Store
	if _, _, _, err := absent.Put(t.Context(), sha, body); err == nil {
		t.Fatal("nil store accepted content")
	}
	store := New(t.TempDir())
	rel, err := RelPath(sha)
	testutil.FailErr(t, "derive object path", err)
	testutil.FailErr(t, "occupy object path", os.MkdirAll(filepath.Join(store.Root(), rel), 0o700))
	if _, _, _, err := store.Put(t.Context(), sha, body); err == nil {
		t.Fatal("directory accepted as retained content")
	}
}

func TestObjectVerificationHonorsCancellation(t *testing.T) {
	store := New(t.TempDir())
	body := []byte("retained")
	rel, _, _, err := store.Put(t.Context(), ContentSHA(body), body)
	testutil.FailErr(t, "publish object", err)
	encoded, err := os.ReadFile(filepath.Join(store.Root(), rel))
	testutil.FailErr(t, "read encoded object", err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if matched, err := store.matchesObject(ctx, rel, int64(len(encoded)), ContentSHA(encoded)); err == nil || matched {
		t.Fatal("canceled verification accepted an object")
	}
	testutil.FailErr(t, "retained object remains readable", store.CopySHA(t.Context(), ContentSHA(body), io.Discard))
}

func TestPublicationHonorsCancellation(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			store := New(t.TempDir())
			body := []byte("retained")
			sha := ContentSHA(body)
			if existing {
				_, _, _, err := store.Put(t.Context(), sha, body)
				testutil.FailErr(t, "seed existing object", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, _, _, err := store.Put(ctx, sha, body); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled publication returned %v", err)
			}
			rel, err := RelPath(sha)
			testutil.FailErr(t, "derive object path", err)
			_, err = os.Stat(filepath.Join(store.Root(), rel))
			if existing {
				testutil.FailErr(t, "existing object survives cancellation", err)
			} else if !os.IsNotExist(err) {
				t.Fatalf("canceled publication created an object: %v", err)
			}
		})
	}
}

func TestPublicationCreatesAFreshPrivateStore(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "objects", "nested"))
	body := []byte("new source object\n")
	rel, stored, oids, err := store.Put(t.Context(), ContentSHA(body), body)
	testutil.FailErr(t, "publish fresh object", err)
	if runtime.GOOS != "windows" {
		for _, path := range []string{store.Root(), filepath.Join(store.Root(), filepath.Dir(rel))} {
			info, err := os.Stat(path)
			testutil.FailErr(t, "stat private object directory", err)
			if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("object directory is not private: mode=%o", info.Mode().Perm())
			}
		}
	}
	info, err := os.Stat(filepath.Join(store.Root(), rel))
	testutil.FailErr(t, "stat fresh object", err)
	if info.Size() != stored || info.Mode().Perm()&0o222 != 0 || oids != ContentGitOIDs(body) {
		t.Fatalf("fresh object size=%d mode=%o oids=%+v", info.Size(), info.Mode().Perm(), oids)
	}
	var retained bytes.Buffer
	testutil.FailErr(t, "read fresh object", store.CopySHA(t.Context(), ContentSHA(body), &retained))
	if !bytes.Equal(retained.Bytes(), body) {
		t.Fatal("fresh object content differs")
	}
}

func TestBodiesStoredTogetherAreAllReadable(t *testing.T) {
	store := New(t.TempDir())
	var bodies []Body
	for i := range putTogether + 3 {
		plain := fmt.Appendf(nil, "body %d", i%(putTogether+1))
		bodies = append(bodies, Body{SHA256: ContentSHA(plain), Plain: plain})
	}
	objects, err := store.PutMany(t.Context(), bodies)
	testutil.FailErr(t, "store bodies", err)
	for i, object := range objects {
		raw, err := store.Get(object.Rel)
		testutil.FailErr(t, "read object", err)
		if !bytes.Equal(raw, bodies[i].Plain) || !store.nameStable(object.Rel) {
			t.Fatalf("object %d holds %q", i, raw)
		}
	}
}

// Another writer's object is not relied on while a power cut can still undo its name.
func TestAnObjectInPublicationIsStoredAgain(t *testing.T) {
	store := New(t.TempDir())
	body := []byte("shared body")
	sha := ContentSHA(body)
	rel, _, _, err := store.Put(t.Context(), sha, body)
	testutil.FailErr(t, "store object", err)
	path := filepath.Join(store.Root(), rel)
	for _, capture := range []string{"memory", "file"} {
		before, err := os.Stat(path)
		testutil.FailErr(t, "stat object", err)
		namesInPublication.Store(path, struct{}{})
		publishObject(t, store, capture, sha, body)
		namesInPublication.Delete(path)
		after, err := os.Stat(path)
		testutil.FailErr(t, "stat stored object", err)
		if os.SameFile(before, after) {
			t.Fatalf("%s capture relied on a name in publication", capture)
		}
	}
}
