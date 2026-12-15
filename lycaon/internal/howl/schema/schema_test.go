package schema

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
)

func TestManifest(t *testing.T) {
	objects, err := Objects()
	if err != nil {
		t.Fatalf("read reference: %v", err)
	}
	names := map[string]Object{}
	for _, o := range objects {
		if _, seen := names[o.Qualified()]; seen {
			t.Fatalf("duplicate %s", o.Name)
		}
		names[o.Qualified()] = o
		if o.Kind == Index && names[o.Owner].Kind != Graph {
			t.Fatalf("non-graph index %s", o.Name)
		}
		if o.Kind == Graph && (!strings.HasPrefix(o.PhysicalSQL(), "CREATE VIRTUAL TABLE ") || len(o.Columns) == 0) {
			t.Fatalf("physical graph %s", o.Name)
		}
		for _, col := range o.Columns {
			if col.Key > 0 && !col.Required {
				t.Errorf("nullable key %s.%s", o.Name, col.Name)
			}
		}
	}
	for name, kind := range map[string]Kind{"calls": Graph, "dependencies": View, "base_calls": Graph, "howl.investigations": Catalog, "rename_requests": Intent} {
		if names[name].Kind != kind {
			t.Errorf("wrong ownership for %s", name)
		}
	}
	objects[0].Columns[0].Name = "edited"
	again, err := Objects()
	if err != nil || again[0].Columns[0].Name == "edited" {
		t.Errorf("manifest mutation escaped caller: %v", err)
	}
}
func TestValidateGraphRows(t *testing.T) {
	objects, err := Objects()
	if err != nil {
		t.Fatalf("read reference: %v", err)
	}
	for _, o := range objects {
		if o.Kind != Graph {
			continue
		}
		row := make([]driver.Value, len(o.Columns))
		keyed := false
		for i, c := range o.Columns {
			keyed = keyed || c.Key != 0
			row[i] = int64(1)
			if c.Type == "TEXT" {
				row[i] = "fixture"
				if c.Name == "support" {
					row[i] = "supported"
				}
			}
		}
		ctx := context.Background()
		if err := o.Validate(ctx, [][]driver.Value{row}); err != nil {
			t.Errorf("%s rejected valid input: %v", o.Name, err)
		}
		if err := o.Validate(ctx, [][]driver.Value{row, row}); keyed && err == nil {
			t.Errorf("%s accepted duplicate keys", o.Name)
		}
		if o.Validate(ctx, [][]driver.Value{row[1:]}) == nil {
			t.Errorf("%s accepted wrong width", o.Name)
		}
		for i, c := range o.Columns {
			v := row[i]
			row[i] = nil
			if (o.Validate(ctx, [][]driver.Value{row}) != nil) != c.Required {
				t.Errorf("%s.%s nullability", o.Name, c.Name)
			}
			row[i] = []byte("bad")
			if o.Validate(ctx, [][]driver.Value{row}) == nil {
				t.Errorf("%s.%s wrong type", o.Name, c.Name)
			}
			row[i] = v
		}
	}
}
