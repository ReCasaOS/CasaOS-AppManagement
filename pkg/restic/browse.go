package restic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// Looking inside a snapshot, and taking some of it back.

// lsNode is one line of `restic ls --json`: the snapshot first, then its nodes.
type lsNode struct {
	StructType string    `json:"struct_type"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	Mtime      time.Time `json:"mtime"`
}

// ls reads what restic lists at dir of a snapshot. Only what sits right under dir
// is kept, and dir itself when it is a file: whether restic lists a folder's
// descendants or only its children has changed between versions, and neither is
// what a person browsing one level wants.
func (e *Engine) ls(ctx context.Context, destinationName, snapshotID, dir string) ([]lsNode, error) {
	out, err := e.call(ctx, destinationName, "ls", "--json", snapshotID, dir)
	if err != nil {
		return nil, err
	}

	nodes := []lsNode{}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for decoder.More() {
		var node lsNode
		if err := decoder.Decode(&node); err != nil {
			return nil, fmt.Errorf("restic listed a snapshot in a form this box does not read: %w", err)
		}
		if node.StructType == "snapshot" || node.Name == "" || node.Path == "" {
			continue
		}

		if path.Dir(node.Path) == dir || (node.Path == dir && node.Type != "dir") {
			nodes = append(nodes, node)
		}
	}

	return nodes, nil
}

// List lists one level of `sub` inside the snapshot taken for remotePath.
func (e *Engine) List(ctx context.Context, destinationName, remotePath, sub string) ([]rclone.File, error) {
	snap, err := e.find(ctx, destinationName, remotePath)
	if err != nil {
		return nil, err
	}

	nodes, err := e.ls(ctx, destinationName, snap.ID, path.Join(snap.Paths[0], sub))
	if err != nil {
		return nil, err
	}

	files := make([]rclone.File, 0, len(nodes))
	for _, node := range nodes {
		files = append(files, rclone.File{Name: node.Name, Directory: node.Type == "dir", Size: node.Size, Modified: node.Mtime})
	}

	return files, nil
}

// CopyBack puts `sub` of the snapshot taken for remotePath on hostPath, with its
// owners and modes, over what is there and deleting nothing.
func (e *Engine) CopyBack(ctx context.Context, destinationName, remotePath, sub, hostPath string) error {
	snap, err := e.find(ctx, destinationName, remotePath)
	if err != nil {
		return err
	}

	abs := path.Join(snap.Paths[0], sub)
	// it sits in a folder of the snapshot: the folder is the root to restore from, and its
	// name the one thing to take. The host path ends in the same name, which the caller
	// built from sub.
	takeOne := func() error {
		_, err := e.call(ctx, destinationName, "restore", snap.ID+":"+path.Dir(abs),
			"--target", filepath.ToSlash(filepath.Dir(hostPath)), "--include", "/"+globEscape(path.Base(abs)))

		return err
	}
	// with folders to leave alone, a folder is restored as its own root, as the whole copy
	// is: restic refuses --include beside --exclude
	if sub != "" && len(backupfilter.From(ctx)) == 0 {
		return takeOne()
	}

	// a folder's contents into the folder, or the one file
	nodes, err := e.ls(ctx, destinationName, snap.ID, abs)
	if err != nil {
		return err
	}
	if len(nodes) == 1 && nodes[0].Path == abs {
		// a file holds nothing to leave alone; asked to, the one copied whole keeps its owner and mode
		if sub != "" || ModesKept(ctx) {
			return takeOne()
		}

		return e.RestoreFile(ctx, destinationName, remotePath, hostPath)
	}

	_, err = e.call(ctx, destinationName, append([]string{"restore", snap.ID + ":" + abs, "--target", hostPath}, excludeArgs(ctx, "")...)...)

	return err
}

type modesKey struct{}

// KeepingModes asks CopyBack to restore a copy that is one file with its owner and mode, as
// restic keeps them, into a folder of its own. Without it the file is written as RestoreFile
// writes it (0600 when it is new): an app's .env or a key must not come back readable by others.
func KeepingModes(ctx context.Context) context.Context {
	return context.WithValue(ctx, modesKey{}, true)
}

// ModesKept says whether ctx asks for it.
func ModesKept(ctx context.Context) bool { kept, _ := ctx.Value(modesKey{}).(bool); return kept }

// globEscape keeps a name from being read as a pattern by --include.
func globEscape(name string) string {
	return backupfilter.Escape(name)
}
