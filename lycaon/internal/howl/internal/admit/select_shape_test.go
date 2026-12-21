package admit

import (
	"strings"
	"testing"
)

func tokenizeForTest(sql string) []string {
	// Split on whitespace while separating punctuation tokens used in SQL clauses.
	replacer := strings.NewReplacer("(", " ( ", ")", " ) ", ",", " , ", ".", " . ", ";", " ; ")
	return strings.Fields(replacer.Replace(sql))
}

type selectShapeCase struct {
	name       string
	sql        string
	plain      bool
	aggregated bool
	table      string
	wantCount  int
	wantNull   bool
}

func TestClassifySelectShape(t *testing.T) {
	cases := []selectShapeCase{
		{
			name:      "plain select single relation",
			sql:       "SELECT message_id, body FROM messages WHERE message_id = 'm1'",
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:      "plain select table-valued function",
			sql:       "SELECT path, base_version_id, head_version_id, hunk, text FROM source_diff('a.go', 'v1', 'v2')",
			plain:     true,
			table:     "source_diff",
			wantCount: 1,
		},
		{
			name:       "distinct rejected as aggregated",
			sql:        "SELECT DISTINCT message_id, body FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "group by rejected as aggregated",
			sql:        "SELECT message_id, body FROM messages GROUP BY message_id",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "aggregate function without group by",
			sql:        "SELECT message_id, body, count(*) FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "window function rejected as aggregated",
			sql:        "SELECT message_id, body, row_number() OVER () FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "compound union rejected as aggregated",
			sql:        "SELECT message_id, body FROM messages UNION SELECT message_id, body FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  2,
		},
		{
			name:      "self join counts two occurrences",
			sql:       "SELECT a.message_id, b.body FROM messages a JOIN messages b ON a.message_id = b.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 2,
		},
		{
			name:      "left join marks right side nullable",
			sql:       "SELECT m.message_id, m.body FROM observations o LEFT JOIN messages m ON o.handle_id = m.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 1,
			wantNull:  true,
		},
		{
			name:      "right join marks left side nullable",
			sql:       "SELECT m.message_id, m.body FROM messages m RIGHT OUTER JOIN observations o ON o.handle_id = m.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 1,
			wantNull:  true,
		},
		{
			name:      "full join marks both sides nullable",
			sql:       "SELECT m.message_id, m.body FROM messages m FULL OUTER JOIN observations o ON o.handle_id = m.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 1,
			wantNull:  true,
		},
		{
			name:      "left side of left join stays non-nullable",
			sql:       "SELECT m.message_id, m.body FROM messages m LEFT JOIN observations o ON o.handle_id = m.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 1,
			wantNull:  false,
		},
		{
			name:      "cte is not plain select",
			sql:       "WITH x AS (SELECT message_id, body FROM messages) SELECT message_id, body FROM x",
			plain:     false,
			table:     "messages",
			wantCount: 1,
		},
	}

	runSelectShapeCases(t, cases)
}

func TestClassifySelectDerivedAndSchemaOrigin(t *testing.T) {
	cases := []selectShapeCase{
		{
			name:       "derived grouped subquery rejected as aggregated",
			sql:        "SELECT message_id, body FROM (SELECT message_id, body FROM messages GROUP BY message_id)",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "derived distinct subquery rejected as aggregated",
			sql:        "SELECT message_id, body FROM (SELECT DISTINCT message_id, body FROM messages)",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "derived union subquery rejected as aggregated",
			sql:        "SELECT message_id, body FROM (SELECT message_id, body FROM messages UNION ALL SELECT message_id, body FROM messages)",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  2,
		},
		{
			name:       "window in order by rejected as aggregated",
			sql:        "SELECT message_id, body FROM messages ORDER BY row_number() OVER ()",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "parenthesized window in order by rejected as aggregated",
			sql:        "SELECT message_id, body FROM messages ORDER BY (row_number() OVER ())",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "aggregate in order by rejected as aggregated",
			sql:        "SELECT message_id, body FROM messages ORDER BY max(ord)",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:      "plain derived single reference preserved",
			sql:       "SELECT message_id, body FROM (SELECT message_id, body FROM messages)",
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:      "schema qualified namesake keeps per-schema count",
			sql:       "SELECT m.message_id, m.body FROM rec.messages m JOIN temp.messages t ON m.message_id = t.message_id",
			plain:     true,
			table:     "messages",
			wantCount: 2,
		},
		{
			name:      "scalar two-arg min stays plain select",
			sql:       "SELECT message_id, body, min(ord, 10) FROM messages",
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:      "scalar two-arg max stays plain select",
			sql:       "SELECT message_id, body, max(ord, 10) FROM messages",
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:       "aggregate one-arg min rejected as aggregated",
			sql:        "SELECT message_id, body, min(ord) FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "aggregate one-arg max rejected as aggregated",
			sql:        "SELECT message_id, body, max(ord) FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:      "quoted scalar two-arg min stays plain select",
			sql:       `SELECT message_id, body, "min"(ord, 10) FROM messages`,
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:       "quoted aggregate one-arg min rejected as aggregated",
			sql:        `SELECT message_id, body, "min"(ord) FROM messages`,
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:       "two-arg min with over window clause rejected as aggregated",
			sql:        "SELECT message_id, body, min(ord, 10) OVER () FROM messages",
			plain:      false,
			aggregated: true,
			table:      "messages",
			wantCount:  1,
		},
		{
			name:      "scalar two-arg min in order by stays plain select",
			sql:       "SELECT message_id, body FROM messages ORDER BY min(ord, 10)",
			plain:     true,
			table:     "messages",
			wantCount: 1,
		},
		{
			name:       "unknown function fails closed on provenance",
			sql:        "SELECT message_id, body, custom_unknown(ord) FROM messages",
			plain:      false,
			aggregated: false,
			table:      "messages",
			wantCount:  1,
		},
	}

	runSelectShapeCases(t, cases)
}

func runSelectShapeCases(t *testing.T, cases []selectShapeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			shape := ClassifySelect(&Plan{SQL: tc.sql, Tokens: tokenizeForTest(tc.sql)})
			if shape.PlainSelect != tc.plain || shape.Aggregated != tc.aggregated {
				t.Fatalf("got plain=%v aggregated=%v, want plain=%v aggregated=%v", shape.PlainSelect, shape.Aggregated, tc.plain, tc.aggregated)
			}
			ref := shape.Tables[tc.table]
			if ref.Count != tc.wantCount || ref.Nullable != tc.wantNull {
				t.Fatalf("table %s got %+v, want count=%d nullable=%v", tc.table, ref, tc.wantCount, tc.wantNull)
			}
		})
	}
}
