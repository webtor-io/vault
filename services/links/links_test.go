package links

import (
	"strings"
	"testing"
)

func TestIs(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"a71016d624820123456789abcdef0123456789ab", true},
		{strings.ToUpper("a71016d624820123456789abcdef0123456789ab"), false},
		{"a71016d624820123456789abcdef0123456789a", false},
		{"9c5db5752b7c0123456789abcdef0123456789ab", false},
		{"0123456789abcdef0123456789abcdef01234567", false},
		{"a71016d62482/../x", false},
	} {
		if got := Is(tc.id); got != tc.want {
			t.Errorf("Is(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}
