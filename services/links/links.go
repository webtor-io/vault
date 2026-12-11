// Package links tells the IDs of link resources (torrent-store's links.Is). A copy: no dependencies.
package links

import "strings"

// Prefix starts every link resource id.
const Prefix = "a71016d62482"

// Is reports whether id is the id of a link resource: 40 lowercase hex
// characters starting with Prefix. It takes the id as received, without case
// folding.
func Is(id string) bool {
	if len(id) != 40 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return strings.HasPrefix(id, Prefix)
}
