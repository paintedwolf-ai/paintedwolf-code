package hoststate

import (
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func sameSchema(a, b map[string]any) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func TestFrozenSchemasPreserveNarrowingAndToolMembership(t *testing.T) {
	schema := func(value any) map[string]any {
		return map[string]any{"type": "object", "properties": map[string]any{
			"agent": map[string]any{"enum": []any{value}},
		}}
	}
	store := newAuthorityMemoStore()
	first := []tools.ToolMeta{{Name: "task", Description: "first", ArgsSchema: schema("reviewer")}}
	offered := store.freezeSchemas(first, nil)
	second := []tools.ToolMeta{{Name: "other", ArgsSchema: schema("reviewer")}}
	deferred := map[string]map[string]any{"task": schema("reviewer")}
	next := store.freezeSchemas(second, deferred)
	if !sameSchema(offered["task"], deferred["task"]) || !sameSchema(first[0].ArgsSchema, deferred["task"]) {
		t.Error("equal active and deferred projections retained separate copies")
	}
	if sameSchema(next["other"], offered["task"]) || len(next) != 1 || len(deferred) != 1 || len(offered) != 1 {
		t.Error("tool names or membership changed across turns")
	}
	delete(deferred, "task")
	if !reflect.DeepEqual(offered["task"], schema("reviewer")) || first[0].Description != "first" {
		t.Error("removing a deferred tool changed the earlier turn")
	}
	for _, v := range []any{"implementer", 1, float64(1), []string{}, []string(nil)} {
		meta := []tools.ToolMeta{{Name: "task", ArgsSchema: schema(v)}}
		got := store.freezeSchemas(meta, nil)["task"]
		if !reflect.DeepEqual(got, schema(v)) || !sameSchema(got, meta[0].ArgsSchema) {
			t.Errorf("projection for %#v changed to %#v", v, got)
		}
	}
}

func TestFrozenSchemaRequiresTypedEqualityEvenOnMemoHit(t *testing.T) {
	store := newAuthorityMemoStore()
	narrow := map[string]any{"enum": []string{"spec"}}
	digest, err := digestAdmittedValue(narrow)
	contractcheck.FailErr(t, "digest narrow schema", err)
	store.schemas.Store(schemaKey{"task", digest}, map[string]any{"enum": []string{"spec", "build"}})
	if !sameSchema(store.shareSchema("task", narrow), narrow) {
		t.Error("reused a wider schema on a digest match")
	}
	for range 2 {
		unsupported := map[string]any{"custom": make(chan int)}
		if !sameSchema(store.shareSchema("custom", unsupported), unsupported) {
			t.Error("replaced a schema outside the digest grammar")
		}
	}
}

func TestFrozenSchemaLifetimeFollowsOverlappingHolds(t *testing.T) {
	freeze := func(store *authorityMemoStore) map[string]any {
		return store.shareSchema("command", map[string]any{"type": "object"})
	}
	release := HoldAuthorityMemos()
	defer release()
	store, err := heldAuthorityMemos()
	contractcheck.FailErr(t, "initial hold", err)
	const count = 8
	var copies [count]map[string]any
	var wg sync.WaitGroup
	for i := range copies {
		wg.Go(func() {
			defer HoldAuthorityMemos()()
			shared, err := heldAuthorityMemos()
			if err != nil {
				t.Errorf("overlapping hold: %v", err)
				return
			}
			copies[i] = freeze(shared)
		})
	}
	wg.Wait()
	for _, schema := range copies {
		if !sameSchema(schema, freeze(store)) {
			t.Fatal("concurrent freezes of the same schema diverged")
		}
	}
	release()
	defer HoldAuthorityMemos()()
	fresh, err := heldAuthorityMemos()
	contractcheck.FailErr(t, "new hold", err)
	if sameSchema(freeze(fresh), copies[0]) {
		t.Error("schema retained beyond final release")
	}
}

func TestFrozenWorkerSchemasAcrossPackOverlays(t *testing.T) {
	defer HoldAuthorityMemos()()
	states, err := WorkerStates(t.Context())
	contractcheck.FailErr(t, "worker states", err)
	var stock TurnAuthority
	for _, state := range states {
		if !state.Excluded && state.Overlay.ID == "stock" {
			stock, err = FreezeWorkerAuthority(t.Context(), state)
			contractcheck.FailErr(t, "freeze stock worker", err)
			break
		}
	}
	for _, state := range states {
		if state.Excluded || state.Overlay.ID == "stock" {
			continue
		}
		other, err := FreezeWorkerAuthority(t.Context(), state)
		contractcheck.FailErr(t, "freeze worker under removed pack", err)
		shared := 0
		for _, meta := range other.Metas {
			schema := stock.Schemas[meta.Name]
			if schema == nil || !reflect.DeepEqual(schema, meta.ArgsSchema) {
				continue
			}
			if _, err := digestAdmittedValue(schema); err != nil {
				continue
			}
			reachable, ok := other.Reach.ToolSchema(meta.Name)
			if !ok || !sameSchema(schema, meta.ArgsSchema) || !sameSchema(schema, other.Schemas[meta.Name]) || !sameSchema(schema, reachable) {
				t.Errorf("%s: %s has separate copies in metadata, projection or reach", state.ID, meta.Name)
			}
			shared++
		}
		if shared > 0 {
			return
		}
	}
	t.Fatal("no shared tool schema between stock and a removed-pack worker")
}
