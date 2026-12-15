// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package vfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
)

var errAboveExport = nfs4.Error(nfs4.NFS4ERR_ROFS)

// ExportedTernVFS limits a TernVFS to the trees under a list of exported
// directories, as the Linux NFSv4 server's pseudo-filesystem does for
// /etc/exports. The directories above an export keep their paths and
// attributes, list only the entries that lead to an export, and refuse
// every change. Everything inside an export is the inner backend's.
//
// The exports are resolved once, by NewExportedTernVFS. An entry above an
// export that no longer names the inode it named then is hidden until a
// restart, so replacing a directory on the way down to an export exposes
// nothing else. Without a handle secret (handle.go), a filehandle is a
// bare inode id, so a client that forges one reaches any inode.
type ExportedTernVFS struct {
	TernVFS
	// above maps each directory above an export, and inside none, to the
	// entries in it that lead to an export: each name and the inode it
	// named at startup.
	above map[InodeID]map[string]InodeID
	// parents records the reverse of the directory edges in above.
	parents map[InodeID]InodeID
	// roots maps the root directory of each export to the export's path.
	roots map[InodeID]string
	// secret keys the MAC in every filehandle; nil leaves them unsigned.
	secret []byte
}

// CheckExports rejects a list of exports unless each is an absolute, clean
// path (no ., .., // or trailing /) and no two overlap. Every inode is then
// in at most one export.
func CheckExports(exports []string) error {
	for i, e := range exports {
		if !path.IsAbs(e) || path.Clean(e) != e {
			return fmt.Errorf("export %q is not an absolute path without . or .. or a trailing /", e)
		}
		for _, other := range exports[:i] {
			switch {
			case e == other:
				return fmt.Errorf("export %q is listed twice", e)
			case under(e, other):
				return fmt.Errorf("export %q is inside export %q; exports must be disjoint", e, other)
			case under(other, e):
				return fmt.Errorf("export %q is inside export %q; exports must be disjoint", other, e)
			}
		}
	}
	return nil
}

// under reports whether path p is strictly below directory dir.
func under(p, dir string) bool {
	return dir == "/" || strings.HasPrefix(p, dir+"/")
}

// NewExportedTernVFS resolves exports, paths of directories from the root
// of fs that pass CheckExports, and limits fs to the trees under them. A
// handleSecret of at least MinHandleSecretSize bytes signs the filehandles;
// nil leaves them bare inode ids.
func NewExportedTernVFS(fs TernVFS, exports []string, handleSecret []byte) (*ExportedTernVFS, error) {
	if err := CheckExports(exports); err != nil {
		return nil, err
	}
	if handleSecret != nil && len(handleSecret) < MinHandleSecretSize {
		return nil, fmt.Errorf("handle secret of %d bytes, shorter than %d", len(handleSecret), MinHandleSecretSize)
	}
	above := make(map[InodeID]map[string]InodeID)
	parents := make(map[InodeID]InodeID)
	roots := make(map[InodeID]string)
	for _, e := range exports {
		dirPath, dirID := "/", fs.RootID()
		var names []string
		if e != "/" {
			names = strings.Split(e[1:], "/")
		}
		for _, name := range names {
			id, err := fs.Lookup(dirID, name)
			if err != nil {
				return nil, fmt.Errorf("export %s: looking up %s: %w", e, path.Join(dirPath, name), err)
			}
			// Disjoint exports put no directory above one inside another.
			if above[dirID] == nil {
				above[dirID] = make(map[string]InodeID)
			}
			above[dirID][name] = id
			parents[id] = dirID
			dirPath, dirID = path.Join(dirPath, name), id
			switch id.Type() {
			case InodeTypeDir:
			case InodeTypeSymlink:
				// The client resolves a symlink itself, so it would never
				// reach the export through this path: export the target.
				return nil, fmt.Errorf("export %s: %s is a symlink; export the directory it points to", e, dirPath)
			default:
				return nil, fmt.Errorf("export %s: %s is not a directory", e, dirPath)
			}
		}
		roots[dirID] = e
	}
	return &ExportedTernVFS{TernVFS: fs, above: above, parents: parents, roots: roots, secret: handleSecret}, nil
}

// AboveExport reports whether directory id is above an export, where every
// change is refused.
func (x *ExportedTernVFS) AboveExport(id InodeID) bool {
	_, ok := x.above[id]
	return ok
}

// shown reports whether the entry name, naming id, in directory dirID is
// visible to clients.
func (x *ExportedTernVFS) shown(dirID InodeID, name string, id InodeID) bool {
	names, ok := x.above[dirID]
	if !ok {
		return true
	}
	want, ok := names[name]
	return ok && id == want
}

// hiddenName reports whether name in dirID is hidden whatever it names,
// which spares the backend call.
func (x *ExportedTernVFS) hiddenName(dirID InodeID, name string) bool {
	names, ok := x.above[dirID]
	_, listed := names[name]
	return ok && !listed
}

func (x *ExportedTernVFS) Lookup(dirID InodeID, name string) (InodeID, error) {
	if x.hiddenName(dirID, name) {
		return 0, os.ErrNotExist
	}
	id, err := x.TernVFS.Lookup(dirID, name)
	if err == nil && !x.shown(dirID, name, id) {
		return 0, os.ErrNotExist
	}
	return id, err
}

// LookupParent follows the configured path back from an export root or
// its ancestors, even if another TernFS client has moved the directory.
func (x *ExportedTernVFS) LookupParent(id InodeID) (InodeID, error) {
	if parent, ok := x.parents[id]; ok {
		return parent, nil
	}
	return x.TernVFS.LookupParent(id)
}

func (x *ExportedTernVFS) LookupEdge(dirID InodeID, name string) (Edge, error) {
	if x.hiddenName(dirID, name) {
		return Edge{}, os.ErrNotExist
	}
	edge, err := x.TernVFS.LookupEdge(dirID, name)
	if err == nil && !x.shown(dirID, name, edge.ID) {
		return Edge{}, os.ErrNotExist
	}
	return edge, err
}

// Readdir drops the hidden entries from each page. A page can then be
// empty with more to come, which the caller already handles.
func (x *ExportedTernVFS) Readdir(dirID InodeID, startHash uint64) ([]DirEntry, uint64, error) {
	entries, next, err := x.TernVFS.Readdir(dirID, startHash)
	if err != nil || !x.AboveExport(dirID) {
		return entries, next, err
	}
	var shown []DirEntry
	for _, e := range entries {
		if x.shown(dirID, e.Name, e.ID) {
			shown = append(shown, e)
		}
	}
	return shown, next, nil
}

func (x *ExportedTernVFS) Mkdir(dirID InodeID, name string) (InodeID, error) {
	if x.AboveExport(dirID) {
		return 0, errAboveExport
	}
	return x.TernVFS.Mkdir(dirID, name)
}

func (x *ExportedTernVFS) Symlink(dirID InodeID, name string, target string) (InodeID, error) {
	if x.AboveExport(dirID) {
		return 0, errAboveExport
	}
	return x.TernVFS.Symlink(dirID, name, target)
}

// ConstructFile refuses a directory above an export too, so that an OPEN
// that would create a file there allocates no transient.
func (x *ExportedTernVFS) ConstructFile(dirID InodeID) (InodeID, Cookie, error) {
	if x.AboveExport(dirID) {
		return 0, Cookie{}, errAboveExport
	}
	return x.TernVFS.ConstructFile(dirID)
}

func (x *ExportedTernVFS) LinkFile(fileID InodeID, cookie Cookie, dirID InodeID, name string, data io.Reader) error {
	if x.AboveExport(dirID) {
		return errAboveExport
	}
	return x.TernVFS.LinkFile(fileID, cookie, dirID, name, data)
}

func (x *ExportedTernVFS) RemoveEdge(dirID InodeID, name string, edge Edge) error {
	if x.AboveExport(dirID) {
		return errAboveExport
	}
	return x.TernVFS.RemoveEdge(dirID, name, edge)
}

func (x *ExportedTernVFS) RenameEdge(srcDirID InodeID, srcName string, edge Edge, dstDirID InodeID, dstName string) error {
	if x.AboveExport(srcDirID) || x.AboveExport(dstDirID) {
		return errAboveExport
	}
	return x.TernVFS.RenameEdge(srcDirID, srcName, edge, dstDirID, dstName)
}

func (x *ExportedTernVFS) SetTime(id InodeID, mtime *time.Time, atime *time.Time) error {
	if x.AboveExport(id) {
		return errAboveExport
	}
	return x.TernVFS.SetTime(id, mtime, atime)
}

// ClassifyMutation reports a refusal above an export as not applied: it
// was made here, and the backend never saw the call.
func (x *ExportedTernVFS) ClassifyMutation(op uint32, err error) MutationOutcome {
	if errors.Is(err, errAboveExport) {
		return MutationNotApplied
	}
	return x.TernVFS.ClassifyMutation(op, err)
}
