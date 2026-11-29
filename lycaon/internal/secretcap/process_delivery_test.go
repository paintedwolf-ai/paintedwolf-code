package secretcap

import (
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func deliveryFixtures(t *testing.T, tool string) (*Resolution, [2]string, func([2]string)) {
	t.Helper()
	service, _, _ := testService(t)
	var refs [2]string
	for i, name := range []string{"first", "second"} {
		meta, err := service.Generate(t.Context(), GenerateRequest{ProjectID: testdbseed.DefaultProjectID,
			SessionID: "root-1", OperationID: name, Name: name, Purpose: "delivery fixture", Scope: ScopeProject})
		testutil.FailErr(t, "create private fixture", err)
		refs[i] = meta.Reference
	}
	ctx := t.Context()
	input := "{Up}" + refs[0] + ":" + refs[1] + ":" + refs[0] + ":public"
	resolution, err := service.Resolve(ctx, map[string]any{"input": input}, ResolveContext{
		ProjectID: testdbseed.DefaultProjectID, ToolName: tool, ToolCallID: "delivery-call"})
	testutil.FailErr(t, "resolve private fixtures", err)
	for _, value := range resolution.values {
		resolution.ApproveRelease(Release{Fingerprints: []secretmatch.SecretFingerprint{value.fingerprint}, Recipients: []secretmatch.Recipient{secretmatch.LocalRecipient, {ID: "provider", Label: "Provider", Surface: secretmatch.SurfaceModel, Kind: secretmatch.DestinationModelProvider}}})
	}
	return resolution, refs, func(want [2]string) {
		t.Helper()
		for i, ref := range refs {
			history, err := service.Uses(ctx, testdbseed.DefaultProjectID, ref, 0)
			testutil.FailErr(t, "read stored use", err)
			if history.Count != 1 || len(history.Items) != 1 || history.Items[0].Delivery != want[i] {
				t.Fatalf("fixture %d expected one %s use", i, want[i])
			}
			recipients := history.Items[0].Recipients
			if want[i] == DeliveryHandedOff {
				if len(recipients) != 1 || recipients[0].Label != secretmatch.LocalRecipient.Label {
					t.Fatalf("fixture %d lost reviewed local recipient", i)
				}
			} else if len(recipients) != 0 {
				t.Fatalf("fixture %d credited an unconfirmed recipient", i)
			}
		}
	}
}

func TestTerminalInputAcceptedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    func(int, int) int
		outcomes [2]string
	}{
		{"zero", func(_, _ int) int { return 0 }, [2]string{DeliveryNotDispatched, DeliveryNotDispatched}},
		{"public control", func(_, _ int) int { return 3 }, [2]string{DeliveryNotDispatched, DeliveryNotDispatched}},
		{"first begins", func(_, _ int) int { return 4 }, [2]string{DeliveryHandedOff, DeliveryNotDispatched}},
		{"before second", func(second, _ int) int { return second }, [2]string{DeliveryHandedOff, DeliveryNotDispatched}},
		{"second begins", func(second, _ int) int { return second + 1 }, [2]string{DeliveryHandedOff, DeliveryHandedOff}},
		{"complete", func(_, size int) int { return size }, [2]string{DeliveryHandedOff, DeliveryHandedOff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, refs, check := deliveryFixtures(t, "terminal_send")
			input, err := r.RenderTerminalInput(r.Arguments["input"].(string))
			testutil.FailErr(t, "render terminal input", err)
			accept, err := input.Prepare(t.Context())
			testutil.FailErr(t, "prepare write", err)
			first, err := r.Substitute(refs[0])
			testutil.FailErr(t, "calculate fixture length", err)
			accept(tc.count(3+len(first)+1, len(input.Bytes())))
			r.Finish(t.Context())
			check(tc.outcomes)
		})
	}
}

func TestProcessUseSettlesOnlyConfirmedStages(t *testing.T) {
	for _, tool := range []string{"command", "verify", "terminal_open"} {
		t.Run(tool, func(t *testing.T) {
			r, refs, check := deliveryFixtures(t, tool)
			release := r.HoldLaunchSettlement(t.Context())
			first, err := r.PrepareProcessFields(t.Context(), []string{"--value=" + refs[0]})
			testutil.FailErr(t, "prepare first stage", err)
			r.Finish(t.Context())
			check([2]string{DeliveryPending, DeliveryPending})
			first.Commit(t.Context())
			_, err = r.PrepareProcessFields(t.Context(), []string{refs[1]})
			testutil.FailErr(t, "prepare unconfirmed second stage", err)
			release()
			check([2]string{DeliveryHandedOff, DeliveryNotDispatched})
		})
	}
}

func TestProcessUseRetainsLostAcknowledgement(t *testing.T) {
	for _, later := range []bool{false, true} {
		r, refs, check := deliveryFixtures(t, "command")
		first, err := r.PrepareProcessFields(t.Context(), []string{refs[0]})
		testutil.FailErr(t, "prepare first target", err)
		first.Unconfirmed()
		want := DeliveryPending
		if later {
			next, err := r.PrepareProcessFields(t.Context(), []string{refs[0]})
			testutil.FailErr(t, "prepare second target", err)
			next.Commit(t.Context())
			want = DeliveryHandedOff
		}
		r.Finish(t.Context())
		check([2]string{want, DeliveryNotDispatched})
	}
}
