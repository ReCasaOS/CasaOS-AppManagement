package restic

import (
	"context"
	"errors"
	"testing"
)

// A folder the manifest marks empty is asked of the repository alone: a stamped
// copy keeps nothing of it, and some destinations read an absent folder as an
// empty one, which a mirror would make of the folder on the box.
func TestAKeptFolderIsAskedOfTheRepositoryAlone(t *testing.T) {
	ask := func(replies map[string]func() ([]byte, error), held bool, path string) (bool, error) {
		t.Helper()
		s := &stamped{}
		r := routerWith(t, &fake{replies: replies}, s, held)
		kept, err := r.RestoreKeptFolder(context.Background(), "nas", path, "/vol")
		if len(s.calls) != 0 {
			t.Fatalf("rclone was asked: %v", s.calls)
		}

		return kept, err
	}
	// what restic 0.19.1 lists: the folder itself, then what is under it
	inside := func(children ...string) map[string]func() ([]byte, error) {
		replies := listing()
		out := `{"struct_type":"snapshot"}` + "\n" + `{"struct_type":"node","name":"data","type":"dir","path":"/vol/data"}`
		for _, child := range children {
			out += "\n" + `{"struct_type":"node","name":"` + child + `","type":"dir","path":"/vol/data/` + child + `"}`
		}
		replies["ls"] = reply(out, nil)
		replies["restore"] = reply("", nil)

		return replies
	}
	restored := inside("sub")

	if kept, err := ask(restored, true, "blog/20261001/volume-data"); !kept || err != nil {
		t.Fatalf("the repository holds it: kept %v, %v", kept, err)
	}
	// a folder with nothing under it: a restore would change nothing
	empty := inside()
	delete(empty, "restore")
	if kept, err := ask(empty, true, "blog/20261001/volume-data"); kept || err != nil {
		t.Fatalf("nothing under it: kept %v, %v", kept, err)
	}
	// the path was a link: restic lists the link and refuses to restore from it
	link := listing()
	link["ls"] = reply(`{"struct_type":"node","name":"data","type":"symlink","path":"/vol/data"}`, nil)
	link["restore"] = reply("", errors.New("path vol/data: not a directory"))
	if kept, err := ask(link, true, "blog/20261001/volume-data"); kept || err != nil {
		t.Fatalf("a link: kept %v, %v", kept, err)
	}
	if kept, err := ask(listing(), true, "blog/20260901/volume-data"); kept || err != nil {
		t.Fatalf("a run the repository does not hold: kept %v, %v", kept, err)
	}
	if kept, err := ask(listing(), false, "blog/20261001/volume-data"); kept || err != nil {
		t.Fatalf("a destination without a repository: kept %v, %v", kept, err)
	}
	refused := errors.New("restic: refused")
	failing := inside("sub")
	failing["restore"] = reply("", refused)
	if _, err := ask(failing, true, "blog/20261001/volume-data"); !errors.Is(err, refused) {
		t.Fatalf("the repository's failure is said: %v", err)
	}
}
