package hardening

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryValidationAndEmptyFailure(t *testing.T) {
	reg := NewRegistry()
	if _, err := reg.RequireNonEmpty(); err == nil {
		t.Fatal("empty route registry must fail")
	}
	if err := reg.Register(Route{ID: RouteID("unknown"), Open: func(context.Context) (*LiveConnection, error) { return nil, nil }}); err == nil {
		t.Fatal("unknown route ID must be rejected")
	}
	if err := reg.Register(Route{ID: RouteSQLite3}); err == nil {
		t.Fatal("nil route constructor must be rejected")
	}
	noop := func(context.Context) (*LiveConnection, error) { return nil, nil }
	if err := reg.Register(Route{ID: RoutePython, Open: noop}); err != nil {
		t.Fatalf("register python: %v", err)
	}
	if err := reg.Register(Route{ID: RouteSQLite3, Open: noop}); err != nil {
		t.Fatalf("register sqlite3: %v", err)
	}
	if err := reg.Register(Route{ID: RouteSQLite3, Open: noop}); err == nil {
		t.Fatal("duplicate route registration must be rejected")
	}
	routes, err := reg.RequireNonEmpty()
	if err != nil {
		t.Fatalf("require non-empty: %v", err)
	}
	if len(routes) != 2 || routes[0].ID != RouteSQLite3 || routes[1].ID != RoutePython {
		t.Fatalf("unexpected canonical route order: %+v", routes)
	}
}

func TestHardeningTableShapeAndSchemaExtraction(t *testing.T) {
	if len(Limits()) != 15 {
		t.Fatalf("got %d SQLITE_LIMIT rows, want 15", len(Limits()))
	}
	if len(Items()) == 0 {
		t.Fatal("hardening items table must be non-empty")
	}
	if len(FileAccessProbes("/tmp/probe.db", "/tmp")) < 6 {
		t.Fatal("file access probes incomplete")
	}
	if FunctionDecision("count") != DecisionApproved || FunctionDecision("sqlite_rename_table") != DecisionDDLOnly || FunctionDecision("readfile") != DecisionRefused {
		t.Fatal("unexpected function classification")
	}
	if ModuleDecision("howl_graph") != DecisionApproved || ModuleDecision("fts5") != DecisionRefused {
		t.Fatal("unexpected module classification")
	}
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "db", "schema.sql"))
	if err != nil {
		t.Fatalf("read internal schema.sql: %v", err)
	}
	tables, err := InternalTablesFromSchema(string(schemaBytes))
	if err != nil {
		t.Fatalf("extract internal tables: %v", err)
	}
	if len(tables) < 10 {
		t.Fatalf("expected internal tables from schema.sql, got %d", len(tables))
	}
}
