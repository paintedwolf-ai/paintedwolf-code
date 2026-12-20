package hardeningtest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
)

func TestRegistryValidationAndEmptyFailure(t *testing.T) {
	reg := NewRegistry()
	if _, err := reg.RequireNonEmpty(); err == nil {
		t.Fatal("empty route registry must fail")
	}
	if err := reg.Register(hardening.Route{ID: hardening.RouteID("unknown"), Open: func(context.Context) (*hardening.LiveConnection, error) { return nil, nil }}); err == nil {
		t.Fatal("unknown route ID must be rejected")
	}
	if err := reg.Register(hardening.Route{ID: hardening.RouteSQLite3}); err == nil {
		t.Fatal("nil route constructor must be rejected")
	}
	noop := func(context.Context) (*hardening.LiveConnection, error) { return nil, nil }
	if err := reg.Register(hardening.Route{ID: hardening.RoutePython, Open: noop}); err != nil {
		t.Fatalf("register python: %v", err)
	}
	if err := reg.Register(hardening.Route{ID: hardening.RouteSQLite3, Open: noop}); err != nil {
		t.Fatalf("register sqlite3: %v", err)
	}
	if err := reg.Register(hardening.Route{ID: hardening.RouteSQLite3, Open: noop}); err == nil {
		t.Fatal("duplicate route registration must be rejected")
	}
	routes, err := reg.RequireNonEmpty()
	if err != nil {
		t.Fatalf("require non-empty: %v", err)
	}
	if len(routes) != 2 || routes[0].ID != hardening.RouteSQLite3 || routes[1].ID != hardening.RoutePython {
		t.Fatalf("unexpected canonical route order: %+v", routes)
	}
}

func TestHardeningTableShapeAndSchemaExtraction(t *testing.T) {
	spec := hardening.Policy()
	if len(spec.Limits) != 15 {
		t.Fatalf("got %d SQLITE_LIMIT rows, want 15", len(spec.Limits))
	}
	if len(spec.Items) == 0 {
		t.Fatal("hardening items table must be non-empty")
	}
	if len(FileAccessProbes("/tmp/probe.db", "/tmp")) < 6 {
		t.Fatal("file access probes incomplete")
	}
	if hardening.FunctionDecision("count") != hardening.DecisionApproved || hardening.FunctionDecision("sqlite_rename_table") != hardening.DecisionDDLOnly || hardening.FunctionDecision("readfile") != hardening.DecisionRefused {
		t.Fatal("unexpected function classification")
	}
	if ModuleDecision("howl_graph") != hardening.DecisionApproved || ModuleDecision("fts5") != hardening.DecisionRefused {
		t.Fatal("unexpected module classification")
	}
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "db", "schema.sql"))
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
