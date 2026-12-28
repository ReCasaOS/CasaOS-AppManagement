package restic

import (
	"strings"
	"testing"
)

// ListingRouter is a router over a repository at "nas" and no stamped copies, with a
// count of the times restic was asked for its snapshots.
func ListingRouter(t *testing.T) (*Router, func() int) {
	f := &fake{replies: listing()}

	return routerWith(t, f, &stamped{}, true), func() int {
		n := 0
		for _, c := range f.calls {
			if strings.Contains(" "+strings.Join(c.args, " ")+" ", " snapshots ") {
				n++
			}
		}

		return n
	}
}
