package postgres

import "testing"

func TestRebindPreservesLiteralsCommentsAndJSONBOperators(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "basic placeholders",
			in:   "SELECT * FROM books WHERE id = ? AND status = ?",
			want: "SELECT * FROM books WHERE id = $1 AND status = $2",
		},
		{
			name: "single-quoted literal with ?",
			in:   "SELECT '?' AS q, title FROM books WHERE title = ? AND note = 'it''s ?'",
			want: "SELECT '?' AS q, title FROM books WHERE title = $1 AND note = 'it''s ?'",
		},
		{
			name: "double-quoted identifier and comments",
			in:   `SELECT "col?" FROM t -- ? comment` + "\n/* ? block */ WHERE a = ?",
			want: `SELECT "col?" FROM t -- ? comment` + "\n/* ? block */ WHERE a = $1",
		},
		{
			name: "jsonb operators preserved",
			in:   "SELECT data ?? 'k', data ?& array['a'], data ?| array['b'] FROM t WHERE id = ?",
			want: "SELECT data ?? 'k', data ?& array['a'], data ?| array['b'] FROM t WHERE id = $1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rebind(tc.in); got != tc.want {
				t.Fatalf("rebind(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
