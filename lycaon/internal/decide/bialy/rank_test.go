//go:build darwin || linux

package bialy_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/bialy"
	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRankRetainsPriorityAcrossBatches(t *testing.T) {
	for _, outcome := range []string{"success", "cancel", "invalid_scores", "engine_error"} {
		t.Run(outcome, func(t *testing.T) {
			second := `printf '{"id":%s,"scores":[2,3]}\n' "$id"`
			switch outcome {
			case "invalid_scores":
				second = `printf '{"id":%s,"scores":[2]}\n' "$id"`
			case "engine_error":
				second = `printf '{"id":%s,"error":"fixture failure"}\n' "$id"`
			}
			client, device, fifo := batchEngine(t, func(gate string) string {
				return strings.Replace(fakeEngine, `    *'"method":"rank"'*)`, `    *'"candidates":["a","b"]'*) read -r release < '`+gate+`'; printf '{"id":%s,"scores":[0,1]}\n' "$id" ;;
    *'"candidates":["c","d"]'*) `+second+` ;;
    *'"candidates":["e"]'*) printf '{"id":%s,"scores":[4]}\n' "$id" ;;
    *'"method":"rank"'*)`, 1)
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type result struct {
				scores []float64
				err    error
			}
			done := make(chan result, 1)
			go func() {
				scores, _, err := client.Rank(ctx, decide.HeadCodeRank, "task", []string{"a", "b", "c", "d", "e"})
				done <- result{scores, err}
			}()
			testutil.WaitFor(t, "the device admits the first batch", func() bool { return device.Snapshot().Active != nil })
			generation := make(chan *inference.Permit, 1)
			go func() {
				permit, err := device.Acquire(t.Context(), inference.Work{Owner: "generation", Generation: 1, Priority: inference.Foreground})
				if err == nil {
					generation <- permit
				}
			}()
			testutil.WaitFor(t, "the second batch queues", func() bool { return device.Snapshot().Queued == 1 })
			if outcome == "cancel" {
				cancel()
			}
			_, err := fifo.WriteString("release\n")
			testutil.FailErr(t, "complete first batch", err)
			got := <-done
			permit := <-generation
			permit.Complete()
			if outcome == "success" {
				testutil.FailErr(t, "rank all batches", got.err)
				if !reflect.DeepEqual(got.scores, []float64{0, 1, 2, 3, 4}) {
					t.Fatalf("scores = %v", got.scores)
				}
			} else {
				want := decide.ErrEngine
				if outcome == "cancel" {
					want = context.Canceled
				}
				if !errors.Is(got.err, want) || got.scores != nil {
					t.Fatalf("failed batch returned scores %v, error %v", got.scores, got.err)
				}
			}
		})
	}
}

func batchEngine(t *testing.T, script func(string) string) (*bialy.Client, *inference.Device, *os.File) {
	t.Helper()
	cfg := fakeConfig(t)
	cfg.Resources = sharedResources(t)
	device, err := cfg.Resources.Devices.Bind(cfg.Resources.PhysicalDevice)
	testutil.FailErr(t, "bind generation", err)
	gate := filepath.Join(t.TempDir(), "gate")
	testutil.FailErr(t, "create response gate", unix.Mkfifo(gate, 0o600))
	fifo, err := os.OpenFile(gate, os.O_RDWR, 0)
	testutil.FailErr(t, "open response gate", err)
	t.Cleanup(func() { _ = fifo.Close() })
	body := strings.Replace(script(gate), `"engine":{`, `"physical_device":{"kind":"pci","address":"0000:03:00.0"},"engine":{`, 1)
	testutil.FailErr(t, "install batch fixture", os.WriteFile(cfg.Binary, []byte(body), 0o755))
	client := bialy.New(cfg)
	t.Cleanup(func() { _ = client.Close() })
	testutil.FailErr(t, "warm decision engine", client.Warm(t.Context()))
	return client, device, fifo
}

func TestRankRejectsSyntheticNullScoreWhileAcceptingNumericZero(t *testing.T) {
	for _, tc := range []struct {
		name      string
		payload   string
		wantErr   bool
		wantScore []float64
	}{
		{name: "synthetic_null", payload: `[0.5,null]`, wantErr: true},
		{name: "numeric_zero_control", payload: `[0.5,0]`, wantErr: false, wantScore: []float64{0.5, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fakeConfig(t)
			body := strings.Replace(fakeEngine, `    *'"method":"rank"'*)`, `    *'"method":"rank"'*) printf '{"id":%s,"scores":`+tc.payload+`}\n' "$id" ;;
    *'"method":"rank_unused"'*)`, 1)
			testutil.FailErr(t, "install score fixture", os.WriteFile(cfg.Binary, []byte(body), 0o755))
			client := bialy.New(cfg)
			t.Cleanup(func() { _ = client.Close() })
			scores, _, err := client.Rank(t.Context(), decide.HeadCodeRank, "task", []string{"a", "b"})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "invalid engine response") || scores != nil {
					t.Fatalf("null score returned scores=%v err=%v, want invalid engine response error", scores, err)
				}
				return
			}
			testutil.FailErr(t, "rank numeric zero", err)
			if !reflect.DeepEqual(scores, tc.wantScore) {
				t.Fatalf("scores = %v, want %v", scores, tc.wantScore)
			}
		})
	}
}
