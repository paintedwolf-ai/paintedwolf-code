package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProjectionReservationOwnsCaptureLifetime(t *testing.T) {
	src := []byte("hello")
	f := File{Size: int64(len(src)), Digest: fmt.Sprintf("%x", sha256.Sum256(src))}
	for _, reason := range []string{"close", "cancel", "revoke", "changed", "size", "released", "growth"} {
		t.Run(reason, func(t *testing.T) {
			c := NewCacheWithBudget(nil)
			defer c.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := &scratchBudget{}
			if _, _, err := c.BeginProjection(ctx, "root", f.Size, b); !errors.Is(err, ErrLimit) || c.Stats().Bytes != 0 {
				t.Fatalf("denial leaked: %v", err)
			}
			b.left = parseBytes(f.Size)
			ctx, done, err := c.BeginProjection(ctx, "root", f.Size, b)
			testutil.FailErr(t, "c.BeginProjection failed", err)
			defer done()
			if _, _, err := c.BeginProjection(ctx, "other", f.Size, nil); !errors.Is(err, ErrRevoked) {
				t.Fatal("rebound active projection")
			}
			file := f
			switch reason {
			case "changed":
				file.Digest = ""
			case "size":
				file.Size++
			case "released":
				done()
			}
			called := false
			err = ProjectCapture(ctx, file, src, func(ctx context.Context) error {
				called = true
				switch reason {
				case "close":
					done()
				case "cancel":
					cancel()
				case "revoke":
					c.Revoke("root")
				case "growth":
					return AdmitSyntax(ctx, nodeBatch+1)
				default:
					t.Fatal("invalid input reached projection")
				}
				if c.Stats().Bytes == 0 || b.left != 0 {
					t.Fatal("released active capture")
				}
				return nil
			})
			done()
			if err == nil || called != (reason != "size" && reason != "changed" && reason != "released") || c.Stats().Bytes != 0 || b.left != parseBytes(f.Size) {
				t.Fatalf("err=%v called=%v stats=%+v scratch=%d", err, called, c.Stats(), b.left)
			}
		})
	}
}
