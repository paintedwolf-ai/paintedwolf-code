package celldigest_test

import (
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/celldigest"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

func TestSQLiteAndGraphCellsBindTheSameTypedValues(t *testing.T) {
	t.Parallel()
	db, conn, err := sqlconn.Open(t.Context(), sqlite.NewPrivateDriver(), ":memory:")
	testutil.FailErr(t, "open SQLite", err)
	defer func() { testutil.FailErr(t, "close pool", db.Close()) }()
	defer func() { testutil.FailErr(t, "close connection", conn.Close()) }()

	long := strings.Repeat("界", 12000)
	seen := make(map[string]int)
	for i, pair := range [][2]any{
		{nil, nil}, {"", nil},
		{int64(1), nil}, {float64(1), nil}, {"1", nil}, {[]byte("1"), nil},
		{int64(-1), nil}, {float64(1.5), nil}, {nil, "1"},
		{"ab", "c"}, {"a", "bc"}, {long + "a", nil}, {long + "b", nil},
		{[]byte{0, 1}, nil}, {[]byte{0, 2}, nil},
	} {
		sqliteRow := celldigest.Stream{Hash: sha256.New()}
		testutil.FailErr(t, "read SQLite row", conn.QueryRowContext(t.Context(), "SELECT ?, ?", pair[0], pair[1]).Scan(sqliteRow, sqliteRow))
		graphRow := celldigest.Stream{Hash: sha256.New()}
		for _, cell := range pair {
			testutil.FailErr(t, "read graph cell", graphRow.Scan(cell))
		}
		key := string(sqliteRow.Sum(nil))
		if key != string(graphRow.Sum(nil)) {
			t.Fatalf("SQLite converted row %d before hashing", i)
		}
		if prior, found := seen[key]; found {
			t.Fatalf("different typed rows %d and %d shared a digest", prior, i)
		}
		seen[key] = i
	}

	// A converted timestamp has already lost its original SQLite representation.
	stream := celldigest.Stream{Hash: sha256.New()}
	testutil.FailErr(t, "scan row prefix", stream.Scan("prefix"))
	prefix := string(stream.Sum(nil))
	if err := stream.Scan(time.Unix(0, 0)); err == nil || string(stream.Sum(nil)) != prefix {
		t.Fatal("unsupported cell accepted or added to the digest")
	}
}
