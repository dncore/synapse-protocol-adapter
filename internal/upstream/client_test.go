package upstream

import (
	"bytes"
	"strings"
	"testing"
)

// TestReadAllWithLimit pins the boundary that decides 413 versus pass-through.
// limit <= 0 is unlimited (limits.max_body_bytes: 0); otherwise a body of
// exactly limit bytes is accepted and limit+1 is not.
func TestReadAllWithLimit(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		limit   int64
		wantErr bool
	}{
		{"zero limit is unlimited", "abc", 0, false},
		{"negative limit is unlimited", "abc", -1, false},
		{"unlimited empty body", "", 0, false},
		{"limit 1, empty", "", 1, false},
		{"limit 1, exactly", "a", 1, false},
		{"limit 1, over", "ab", 1, true},
		{"limit 8, one under", "1234567", 8, false},
		{"limit 8, exact", "12345678", 8, false},
		{"limit 8, one over", "123456789", 8, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadAllWithLimit(strings.NewReader(tc.body), tc.limit)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("limit %d, %d-byte body: want error, got %d bytes", tc.limit, len(tc.body), len(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("limit %d, %d-byte body: unexpected error: %v", tc.limit, len(tc.body), err)
			}
			if !bytes.Equal(got, []byte(tc.body)) {
				t.Fatalf("got %q, want %q", got, tc.body)
			}
		})
	}
}
