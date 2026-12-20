package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadBlobsRequiresPositiveBudget(t *testing.T) {
	t.Parallel()
	for _, budget := range []int64{0, -1, -1024} {
		err := ReadBlobs(context.Background(), t.TempDir(), nil, budget, func(int, []byte, error) error {
			t.Fatal("yield should not be called")
			return nil
		})
		if err == nil {
			t.Fatalf("ReadBlobs(maxBytes=%d) succeeded, want error", budget)
		}
	}
}

func TestBlobBatchOversizedDeclaredHeaderDoesNotAllocate(t *testing.T) {
	t.Parallel()

	t.Run("T3 huge declared blob size discards without allocation", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 64
		const declaredHuge = int64(1) << 40 // 1 TiB declared in header

		var yieldedErr error
		parser := &blobBatch{
			ctx:      context.Background(),
			maxBytes: maxBytes,
			want:     2,
			yield: func(index int, content []byte, err error) error {
				if index == 0 {
					yieldedErr = err
					if content != nil {
						t.Fatalf("oversized blob yielded content len=%d, want nil", len(content))
					}
				}
				return nil
			},
		}

		header := fmt.Sprintf("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob %d\n", declaredHuge)
		if _, err := parser.Write([]byte(header)); err != nil {
			testutil.FailErr(t, "write huge header", err)
		}
		if !parser.discard {
			t.Fatal("expected parser.discard = true for oversized declared blob")
		}
		if parser.content != nil || cap(parser.content) != 0 {
			t.Fatalf("oversized blob allocated cap=%d, want 0", cap(parser.content))
		}
		if parser.remaining != declaredHuge {
			t.Fatalf("remaining = %d, want %d", parser.remaining, declaredHuge)
		}
		if yieldedErr != nil {
			t.Fatalf("unexpected early yield err=%v", yieldedErr)
		}
	})

	t.Run("one past limit yields ErrBlobTooLarge and continues batch", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 8
		type result struct {
			content string
			err     error
		}
		var got []result
		parser := &blobBatch{
			ctx:      context.Background(),
			maxBytes: maxBytes,
			want:     3,
			yield: func(_ int, content []byte, err error) error {
				got = append(got, result{content: string(content), err: err})
				return nil
			},
		}

		stream := "" +
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 9\n123456789\n" +
			"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb blob 8\n12345678\n" +
			"cccccccccccccccccccccccccccccccccccccccc blob 0\n\n"
		if _, err := parser.Write([]byte(stream)); err != nil {
			testutil.FailErr(t, "write batch stream", err)
		}
		if len(got) != 3 {
			t.Fatalf("yielded %d items, want 3", len(got))
		}
		if !errors.Is(got[0].err, ErrBlobTooLarge) || got[0].content != "" {
			t.Fatalf("item 0 = %+v, want ErrBlobTooLarge", got[0])
		}
		if got[1].err != nil || got[1].content != "12345678" {
			t.Fatalf("item 1 = %+v, want exact 8-byte content", got[1])
		}
		if got[2].err != nil || got[2].content != "" {
			t.Fatalf("item 2 = %+v, want empty blob", got[2])
		}
	})

	t.Run("caps eager capacity for large valid header", func(t *testing.T) {
		t.Parallel()
		const maxBytes = 10 << 20
		const declared = 4 << 20
		parser := &blobBatch{
			ctx:      context.Background(),
			maxBytes: maxBytes,
			want:     1,
			yield:    func(int, []byte, error) error { return nil },
		}
		header := fmt.Sprintf("dddddddddddddddddddddddddddddddddddddddd blob %d\n", declared)
		if _, err := parser.Write([]byte(header)); err != nil {
			testutil.FailErr(t, "write large valid header", err)
		}
		if parser.discard {
			t.Fatal("valid blob within budget was marked discard")
		}
		if cap(parser.content) > maxBlobInitialAlloc {
			t.Fatalf("eager cap = %d, want <= %d", cap(parser.content), maxBlobInitialAlloc)
		}
	})

	t.Run("rejects oversized header line", func(t *testing.T) {
		t.Parallel()
		parser := &blobBatch{
			ctx:      context.Background(),
			maxBytes: 64,
			want:     1,
			yield:    func(int, []byte, error) error { return nil },
		}
		if _, err := parser.Write([]byte(strings.Repeat("x", maxBlobHeaderBytes+1))); err == nil {
			t.Fatal("expected error for oversized batch header")
		}
	})
}
