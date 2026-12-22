package sqlite

import (
	"context"
	"database/sql"
	"testing"
)

func TestStatementColumnsFromExecutingStatement(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `CREATE TABLE notes(id TEXT, body TEXT); INSERT INTO notes VALUES('n1', 'hello');`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var got []ColumnInfo
	calls := 0
	if err := conn.Raw(func(raw any) error {
		raw.(interface{ SetStatementColumns(func([]ColumnInfo)) }).SetStatementColumns(func(info []ColumnInfo) {
			calls++
			got = info
		})
		return nil
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	defer func() {
		_ = conn.Raw(func(raw any) error {
			raw.(interface{ SetStatementColumns(func([]ColumnInfo)) }).SetStatementColumns(nil)
			return nil
		})
	}()

	rows, err := conn.QueryContext(ctx, `SELECT id, body, lower(id) AS folded, 'const' AS lit FROM notes`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	if calls != 1 {
		t.Fatalf("expected 1 callback invocation from executing statement, got %d", calls)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 columns, got %d: %+v", len(got), got)
	}
	if got[0].DatabaseName != "main" || got[0].TableName != "notes" || got[0].OriginName != "id" {
		t.Fatalf("col 0 origin mismatch: %+v", got[0])
	}
	if got[1].DatabaseName != "main" || got[1].TableName != "notes" || got[1].OriginName != "body" {
		t.Fatalf("col 1 origin mismatch: %+v", got[1])
	}
	if got[2].TableName != "" || got[2].OriginName != "" {
		t.Fatalf("expression col 2 unexpectedly reported origin: %+v", got[2])
	}
	if got[3].TableName != "" || got[3].OriginName != "" {
		t.Fatalf("constant col 3 unexpectedly reported origin: %+v", got[3])
	}
}
