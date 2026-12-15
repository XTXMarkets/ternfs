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

var (
	errAboveExport = nfs4.Error(nfs4.NFS4ERR_ROFS)
	errExcluded    = nfs4.Error(nfs4.NFS4ERR_ACCESS)
)

// ExportedTernVFS limits a TernVFS to the trees under a list of exported
// directories, as the Linux NFSv4 server's pseudo-filesystem does for
// /etc/exports. The directories above an export keep their paths and
// attributes, list only the entries that lead to an export, and refuse
// every change. Everything inside an export is the inner backend's.
//
// An excluded directory is a directory inside an export that clients
// cannot reach. It is left out of its parent's listing, and every
// operation that names it gets NFS4ERR_ACCESS: a lookup, a creation or a
// rename over it. It is excluded both as the inode it was at startup,
// wherever that is later moved inside the exports, and as its name in its
// parent at startup, whatever that later names.
//
// The exports and the excluded directories are resolved once, by
// NewExportedTernVFS. An entry above an export that no longer names the
// inode it named then is hidden until a restart, so replacing a directory
// on the way down to an export exposes nothing else. Without a handle
// secret (handle.go), a filehandle is a bare inode id, so a client that
// forges one reaches any inode.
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
	// excluded maps each excluded directory to its path.
	excluded map[InodeID]string
	// excludedNames maps the parent of each excluded directory to the
	// names the excluded directories had in it at startup.
	excludedNames map[InodeID]map[string]struct{}
	// secret keys the MAC in every filehandle; nil leaves them unsigned.
	secret []byte
}

// CheckExports rejects a list of exports unless each is an absolute, clean
// path (no ., .., // or trailing /) and no two overlap. Every inode is then
// in at most one export. It rejects a list of excludes unless each is such
// a path too, is strictly inside an export, and is not inside another
// exclude.
func CheckExports(exports []string, excludes []string) error {
	clean := func(kind string, p string) error {
		if !path.IsAbs(p) || path.Clean(p) != p {
			return fmt.Errorf("%s %q is not an absolute path without . or .. or a trailing /", kind, p)
		}
		return nil
	}
	for i, e := range exports {
		if err := clean("export", e); err != nil {
			return err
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
	for i, e := range excludes {
		if err := clean("exclude", e); err != nil {
			return err
		}
		inside := false
		for _, export := range exports {
			if e == export {
				return fmt.Errorf("exclude %q is an export; remove the export instead", e)
			}
			inside = inside || under(e, export)
		}
		if !inside {
			return fmt.Errorf("exclude %q is not inside an export", e)
		}
		for _, other := range excludes[:i] {
			switch {
			case e == other:
				return fmt.Errorf("exclude %q is listed twice", e)
			case under(e, other):
				return fmt.Errorf("exclude %q is inside exclude %q", e, other)
			case under(other, e):
				return fmt.Errorf("exclude %q is inside exclude %q", other, e)
			}
		}
	}
	return nil
}

// under reports whether path p is strictly below directory dir.
func under(p, dir string) bool {
	return dir == "/" || strings.HasPrefix(p, dir+"/")
}

// NewExportedTernVFS resolves exports and excludes, paths of directories
// from the root of fs that pass CheckExports, and limits fs to the trees
// under the exports less those under the excludes. A handleSecret of at
// least MinHandleSecretSize bytes signs the filehandles; nil leaves them
// bare inode ids.
func NewExportedTernVFS(fs TernVFS, exports []string, excludes []string, handleSecret []byte) (*ExportedTernVFS, error) {
	if err := CheckExports(exports, excludes); err != nil {
		return nil, err
	}
	if handleSecret != nil && len(handleSecret) < MinHandleSecretSize {
		return nil, fmt.Errorf("handle secret of %d bytes, shorter than %d", len(handleSecret), MinHandleSecretSize)
	}
	x := &ExportedTernVFS{
		TernVFS:       fs,
		above:         make(map[InodeID]map[string]InodeID),
		parents:       make(map[InodeID]InodeID),
		roots:         make(map[InodeID]string),
		excluded:      make(map[InodeID]string),
		excludedNames: make(map[InodeID]map[string]struct{}),
		secret:        handleSecret,
	}
	for _, e := range exports {
		// Disjoint exports put no directory above one inside another.
		id, err := resolveDirectory(fs, "export", e, func(dirID InodeID, name string, id InodeID) {
			if x.above[dirID] == nil {
				x.above[dirID] = make(map[string]InodeID)
			}
			x.above[dirID][name] = id
			x.parents[id] = dirID
		})
		if err != nil {
			return nil, err
		}
		x.roots[id] = e
	}
	for _, e := range excludes {
		var parent InodeID
		id, err := resolveDirectory(fs, "exclude", e, func(dirID InodeID, name string, id InodeID) {
			parent = dirID
		})
		if err != nil {
			return nil, err
		}
		x.excluded[id] = e
		if x.excludedNames[parent] == nil {
			x.excludedNames[parent] = make(map[string]struct{})
		}
		x.excludedNames[parent][path.Base(e)] = struct{}{}
	}
	return x, nil
}

// resolveDirectory walks p, the path of an export or an exclude (kind),
// from the root of fs and returns its inode. It calls step for each entry
// on the way: the directory, the name in it and the inode the name names.
// Every entry must be a directory.
func resolveDirectory(fs TernVFS, kind string, p string, step func(dirID InodeID, name string, id InodeID)) (InodeID, error) {
	dirPath, dirID := "/", fs.RootID()
	var names []string
	if p != "/" {
		names = strings.Split(p[1:], "/")
	}
	for _, name := range names {
		id, err := fs.Lookup(dirID, name)
		if err != nil {
			return 0, fmt.Errorf("%s %s: looking up %s: %w", kind, p, path.Join(dirPath, name), err)
		}
		step(dirID, name, id)
		dirPath, dirID = path.Join(dirPath, name), id
		switch id.Type() {
		case InodeTypeDir:
		case InodeTypeSymlink:
			// The client resolves a symlink itself, so it would never
			// reach the directory through this path: name the target.
			return 0, fmt.Errorf("%s %s: %s is a symlink; %s the directory it points to", kind, p, dirPath, kind)
		default:
			return 0, fmt.Errorf("%s %s: %s is not a directory", kind, p, dirPath)
		}
	}
	return dirID, nil
}

// AboveExport reports whether directory id is above an export, where every
// change is refused.
func (x *ExportedTernVFS) AboveExport(id InodeID) bool {
	_, ok := x.above[id]
	return ok
}

// Excluded reports whether id is an excluded directory.
func (x *ExportedTernVFS) Excluded(id InodeID) bool {
	_, ok := x.excluded[id]
	return ok
}

// excludedName reports whether name in dirID named an excluded directory
// at startup.
func (x *ExportedTernVFS) excludedName(dirID InodeID, name string) bool {
	_, ok := x.excludedNames[dirID][name]
	return ok
}

// shown reports whether the entry name, naming id, in directory dirID is
// visible to clients.
func (x *ExportedTernVFS) shown(dirID InodeID, name string, id InodeID) bool {
	if x.Excluded(id) || x.excludedName(dirID, name) {
		return false
	}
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

// lookupError is the error of a lookup of name in dirID that found id but
// does not show it: an excluded directory is refused, and a name above an
// export that does not lead to one does not exist.
func (x *ExportedTernVFS) lookupError(dirID InodeID, name string, id InodeID) error {
	switch {
	case x.Excluded(id) || x.excludedName(dirID, name):
		return errExcluded
	case !x.shown(dirID, name, id):
		return os.ErrNotExist
	}
	return nil
}

func (x *ExportedTernVFS) Lookup(dirID InodeID, name string) (InodeID, error) {
	if x.excludedName(dirID, name) {
		return 0, errExcluded
	}
	if x.hiddenName(dirID, name) {
		return 0, os.ErrNotExist
	}
	id, err := x.TernVFS.Lookup(dirID, name)
	if err == nil {
		err = x.lookupError(dirID, name, id)
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (x *ExportedTernVFS) LookupEdge(dirID InodeID, name string) (Edge, error) {
	if x.excludedName(dirID, name) {
		return Edge{}, errExcluded
	}
	if x.hiddenName(dirID, name) {
		return Edge{}, os.ErrNotExist
	}
	edge, err := x.TernVFS.LookupEdge(dirID, name)
	if err == nil {
		err = x.lookupError(dirID, name, edge.ID)
	}
	if err != nil {
		return Edge{}, err
	}
	return edge, nil
}

// LookupParent follows the configured path back from an export root or
// its ancestors, even if another TernFS client has moved the directory.
// It refuses an excluded parent, which only a client holding a filehandle
// from before the directory was excluded can ask for.
func (x *ExportedTernVFS) LookupParent(id InodeID) (InodeID, error) {
	if parent, ok := x.parents[id]; ok {
		return parent, nil
	}
	parent, err := x.TernVFS.LookupParent(id)
	if err == nil && x.Excluded(parent) {
		return 0, errExcluded
	}
	return parent, err
}

// Readdir drops the hidden entries from each page. A page can then be
// empty with more to come, which the caller already handles.
func (x *ExportedTernVFS) Readdir(dirID InodeID, startHash uint64) ([]DirEntry, uint64, error) {
	entries, next, err := x.TernVFS.Readdir(dirID, startHash)
	if err != nil || len(x.excluded) == 0 && !x.AboveExport(dirID) {
		return entries, next, err
	}
	// Most pages inside an export hide nothing, and are returned as they
	// are.
	var shown []DirEntry
	hidden := false
	for i, e := range entries {
		switch {
		case x.shown(dirID, e.Name, e.ID):
			if hidden {
				shown = append(shown, e)
			}
		case !hidden:
			hidden = true
			shown = append(make([]DirEntry, 0, len(entries)-1), entries[:i]...)
		}
	}
	if !hidden {
		return entries, next, nil
	}
	return shown, next, nil
}

func (x *ExportedTernVFS) Mkdir(dirID InodeID, name string) (InodeID, error) {
	if x.AboveExport(dirID) {
		return 0, errAboveExport
	}
	if x.excludedName(dirID, name) {
		return 0, errExcluded
	}
	return x.TernVFS.Mkdir(dirID, name)
}

func (x *ExportedTernVFS) Symlink(dirID InodeID, name string, target string) (InodeID, error) {
	if x.AboveExport(dirID) {
		return 0, errAboveExport
	}
	if x.excludedName(dirID, name) {
		return 0, errExcluded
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
	if x.excludedName(dirID, name) {
		return errExcluded
	}
	return x.TernVFS.LinkFile(fileID, cookie, dirID, name, data)
}

func (x *ExportedTernVFS) RemoveEdge(dirID InodeID, name string, edge Edge) error {
	if x.AboveExport(dirID) {
		return errAboveExport
	}
	if x.Excluded(edge.ID) || x.excludedName(dirID, name) {
		return errExcluded
	}
	return x.TernVFS.RemoveEdge(dirID, name, edge)
}

func (x *ExportedTernVFS) RenameEdge(srcDirID InodeID, srcName string, edge Edge, dstDirID InodeID, dstName string) error {
	if x.AboveExport(srcDirID) || x.AboveExport(dstDirID) {
		return errAboveExport
	}
	if x.Excluded(edge.ID) || x.excludedName(srcDirID, srcName) || x.excludedName(dstDirID, dstName) {
		return errExcluded
	}
	return x.TernVFS.RenameEdge(srcDirID, srcName, edge, dstDirID, dstName)
}

func (x *ExportedTernVFS) SetTime(id InodeID, mtime *time.Time, atime *time.Time) error {
	if x.AboveExport(id) {
		return errAboveExport
	}
	return x.TernVFS.SetTime(id, mtime, atime)
}

// ClassifyMutation reports a refusal above an export or for an excluded
// directory as not applied: it was made here, and the backend never saw
// the call.
func (x *ExportedTernVFS) ClassifyMutation(op uint32, err error) MutationOutcome {
	if errors.Is(err, errAboveExport) || errors.Is(err, errExcluded) {
		return MutationNotApplied
	}
	return x.TernVFS.ClassifyMutation(op, err)
}
