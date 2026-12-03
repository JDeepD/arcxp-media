package cmd

import "testing"

func TestIsReadOnlyQuery(t *testing.T) {
	cases := []struct {
		sql  string
		want bool
	}{
		{"SELECT * FROM assets", true},
		{"  -- leading comment\n  SELECT COUNT(*) FROM assets", true},
		{"/* block comment */\n-- second comment\nSELECT 1", true},
		{"SHOW TABLES", true},
		{"EXPLAIN QUERY PLAN SELECT * FROM assets", true},
		{"DESCRIBE wp_posts", true},
		{"PRAGMA table_info(assets)", true},
		{"PRAGMA journal_mode", true},
		{"PRAGMA journal_mode = WAL", false},
		{"PRAGMA writable_schema=ON", false},
		{"WITH cte AS (SELECT 1) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT id FROM assets WHERE status='failed') DELETE FROM assets WHERE id IN (SELECT id FROM cte)", false},
		{"WITH cte AS (SELECT 'DELETE' AS txt) SELECT * FROM cte", true},
		{"WITH cte AS (SELECT id FROM assets) UPDATE assets SET status='pending' WHERE id IN (SELECT id FROM cte)", false},
		{"UPDATE assets SET status='pending'", false},
		{"DELETE FROM assets", false},
		{"INSERT INTO meta VALUES ('k','v')", false},
		{"/* comment */ UPDATE assets SET status='pending'", false},
		{"-- only a comment", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := isReadOnlyQuery(tc.sql); got != tc.want {
			t.Errorf("isReadOnlyQuery(%q) = %v, want %v", tc.sql, got, tc.want)
		}
	}
}
