package blobstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPutContextCancellationAfterPlaintextDoesNotPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	source := &cancelAtEOF{Reader: bytes.NewReader(bytes.Repeat([]byte("fixture"), 10000)), cancel: cancel}
	store := Store{Root: root, Dir: "fixture-output"}
	blob, err := store.PutStream(ctx, "body.bin", source, bytebound.Materialization(1<<20), fixtureCodecMemory{}, "", nil)
	if !errors.Is(err, context.Canceled) || blob.ID != "" {
		t.Fatalf("canceled storage published: %+v %v", blob, err)
	}
	files := 0
	err = filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files++
		}
		return nil
	})
	testutil.FailErr(t, "inspect canceled storage", err)
	if files != 0 {
		t.Fatalf("canceled storage retained %d files", files)
	}
}

// The room a stream needs while it is stored is the room it keeps afterwards,
// and the caller hears it before the next bytes are read.
func TestStoredStreamNeverLiesOnDiskUncompressed(t *testing.T) {
	store := Store{Root: t.TempDir(), Dir: "fixture-output"}
	const size = 8 << 20
	var reported, largest int64
	source := &observedReader{Reader: io.LimitReader(repeatedText{}, size), before: func() {
		held := storeBytes(t, store.Root)
		if held != reported {
			t.Errorf("%d bytes lie on disk, %d were reported", held, reported)
		}
		largest = max(largest, held)
	}}
	blob, err := store.PutStream(t.Context(), "body.bin", source, bytebound.Materialization(size), fixtureCodecMemory{}, "", func(n int64) { reported = n })
	testutil.FailErr(t, "store stream", err)
	if blob.Size != size {
		t.Fatalf("stored %d plain bytes, want %d", blob.Size, size)
	}
	if kept := storeBytes(t, store.Root); kept != reported || largest > kept {
		t.Fatalf("kept %d bytes, reported %d, held up to %d while storing", kept, reported, largest)
	}
}

func TestPutStreamClaimsUnderCommitLockAgainstConcurrentDiscard(t *testing.T) {
	store := Store{Root: t.TempDir(), Dir: "fixture-output"}
	body := bytes.Repeat([]byte("shared chat output\n"), 256)
	const rounds = 24
	for i := range rounds {
		claimA := fmt.Sprintf("chat-a-claim-%d", i)
		claimB := fmt.Sprintf("chat-b-claim-%d", i)
		blobA, err := store.PutStream(t.Context(), "body.bin", bytes.NewReader(body), bytebound.Materialization(len(body)), fixtureCodecMemory{}, claimA, nil)
		testutil.FailErr(t, "chat A store", err)
		claimed, err := store.HasRetentionClaim(claimA, blobA.ID)
		testutil.FailErr(t, "check chat A claim", err)
		if !claimed {
			t.Fatalf("round %d: chat A claim missing immediately after PutStream", i)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var blobB Blob
		var putErr, discardErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			blobB, putErr = store.PutStream(t.Context(), "body.bin", bytes.NewReader(body), bytebound.Materialization(len(body)), fixtureCodecMemory{}, claimB, nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			if err := store.Release(claimA, []string{blobA.ID}); err != nil {
				discardErr = err
				return
			}
			_, discardErr = store.DiscardStagedBefore(blobA.ID, time.Time{})
		}()
		close(start)
		wg.Wait()
		testutil.FailErr(t, "chat B store", putErr)
		testutil.FailErr(t, "chat A discard", discardErr)

		claimedB, err := store.HasRetentionClaim(claimB, blobB.ID)
		testutil.FailErr(t, "check chat B claim", err)
		if !claimedB {
			t.Fatalf("round %d: chat B claim missing after concurrent discard", i)
		}
		reader, err := store.OpenStream(blobB)
		testutil.FailErr(t, "open chat B stream after concurrent discard", err)
		got, err := io.ReadAll(reader)
		testutil.FailErr(t, "read chat B stream", errors.Join(err, reader.Close()))
		if !bytes.Equal(got, body) {
			t.Fatalf("round %d: read %d bytes, want %d", i, len(got), len(body))
		}
		testutil.FailErr(t, "release chat B", store.Release(claimB, []string{blobB.ID}))
		_, err = store.DiscardStagedBefore(blobB.ID, time.Time{})
		testutil.FailErr(t, "discard chat B", err)
	}
}

type repeatedText struct{}

func (repeatedText) Read(p []byte) (int, error) { return copy(p, "fixture line\n"), nil }

type observedReader struct {
	io.Reader
	before func()
}

func (r *observedReader) Read(p []byte) (int, error) {
	r.before()
	return r.Reader.Read(p)
}

func storeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	testutil.FailErr(t, "measure store", filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			total += info.Size()
		}
		return err
	}))
	return total
}

type cancelAtEOF struct {
	*bytes.Reader
	cancel context.CancelFunc
}

func (r *cancelAtEOF) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		r.cancel()
	}
	return n, err
}

type fixtureCodecMemory struct{}

func (fixtureCodecMemory) Reserve(context.Context, int64) (func(), error) { return func() {}, nil }

func TestPutAtCancellationPreservesPublishedBodyAndReleasesStage(t *testing.T) {
	store := Store{Root: t.TempDir()}
	const rel = "tool-output/body.txt"
	_, err := store.PutAt(t.Context(), rel, bytes.NewBufferString("published"), bytebound.Materialization(1<<20))
	testutil.FailErr(t, "publish original body", err)
	before, err := os.ReadFile(filepath.Join(store.Root, rel))
	testutil.FailErr(t, "read original body", err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := &cancelAtEOF{Reader: bytes.NewReader(bytes.Repeat([]byte("replacement"), 10000)), cancel: cancel}
	blob, err := store.PutAt(ctx, rel, reader, bytebound.Materialization(1<<20))
	if !errors.Is(err, context.Canceled) || blob.ID != "" {
		t.Fatalf("canceled replacement published: %+v %v", blob, err)
	}
	after, err := os.ReadFile(filepath.Join(store.Root, rel))
	testutil.FailErr(t, "read surviving body", err)
	if !bytes.Equal(before, after) {
		t.Fatal("canceled replacement changed the published body")
	}
	files := 0
	testutil.FailErr(t, "inspect publication and staging", filepath.WalkDir(store.Root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files++
		}
		return nil
	}))
	if files != 1 {
		t.Fatalf("canceled replacement retained staging files: %d files", files)
	}
}
