//go:build linux

package restic_test

import (
	"context"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
)

// CasaOS#421: one listing for the apps and each app's runs, not one more per app.
func TestTheContentsOfARepositoryAreListedOnce(t *testing.T) {
	r, listings := restic.ListingRouter(t)

	held, err := service.DestinationContents(context.Background(), r, "nas", nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(held) != 2 || held[0].App != "blog" || len(held[0].Stamps) != 2 || held[1].App != "wiki" || len(held[1].Stamps) != 1 {
		t.Fatalf("%+v", held)
	}
	if n := listings(); n != 1 {
		t.Fatalf("the snapshots were listed %d times", n)
	}
}
