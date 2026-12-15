// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
)

// exportTree builds /projects/{alpha/file,other} and /top in a local
// backend.
func exportTree(t *testing.T) *LocalTernVFS {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	for _, dir := range []string{"projects/alpha", "projects/other", "top"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "projects/alpha/file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckLocalRoot(root); err != nil {
		t.Fatal(err)
	}
	return NewLocalTernVFS(root)
}

func lookupPath(t *testing.T, fs TernVFS, p string) InodeID {
	t.Helper()
	id := fs.RootID()
	for _, name := range strings.Split(strings.Trim(p, "/"), "/") {
		var err error
		if id, err = fs.Lookup(id, name); err != nil {
			t.Fatalf("looking up %s: %v", p, err)
		}
	}
	return id
}

func listNames(t *testing.T, fs TernVFS, dir InodeID) []string {
	t.Helper()
	var names []string
	for hash := uint64(0); ; {
		entries, next, err := fs.Readdir(dir, hash)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, e.Name)
		}
		if next == 0 {
			slices.Sort(names)
			return names
		}
		hash = next
	}
}

// The directories above an export show only the way down to it and refuse
// every change; the export itself is the backend's.
func TestExportedTernVFS(t *testing.T) {
	inner := exportTree(t)
	fs, err := NewExportedTernVFS(inner, []string{"/projects/alpha"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := fs.RootID()
	projects := lookupPath(t, fs, "/projects")
	alpha := lookupPath(t, fs, "/projects/alpha")

	for _, tc := range []struct {
		dir  InodeID
		want []string
	}{
		{root, []string{"projects"}},
		{projects, []string{"alpha"}},
		{alpha, []string{"file"}},
	} {
		if got := listNames(t, fs, tc.dir); !slices.Equal(got, tc.want) {
			t.Errorf("Readdir %#x = %q, want %q", tc.dir, got, tc.want)
		}
	}
	for _, tc := range []struct {
		dir  InodeID
		name string
	}{{root, "top"}, {projects, "other"}} {
		if _, err := fs.Lookup(tc.dir, tc.name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Lookup %s: %v, want not exist", tc.name, err)
		}
		if _, err := fs.LookupEdge(tc.dir, tc.name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("LookupEdge %s: %v, want not exist", tc.name, err)
		}
	}
	if parent, err := fs.LookupParent(alpha); err != nil || parent != projects {
		t.Errorf("LookupParent of the export = %#x, %v, want %#x", parent, err, projects)
	}

	edge, err := fs.LookupEdge(projects, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	fileEdge, err := fs.LookupEdge(alpha, "file")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var refusal error
	for _, tc := range []struct {
		op     string
		mutate func() error
	}{
		{"Mkdir", func() error { _, err := fs.Mkdir(projects, "new"); return err }},
		{"Symlink", func() error { _, err := fs.Symlink(root, "link", "/top"); return err }},
		{"ConstructFile", func() error { _, _, err := fs.ConstructFile(root); return err }},
		{"RemoveEdge", func() error { return fs.RemoveEdge(projects, "alpha", edge) }},
		{"RenameEdge out", func() error { return fs.RenameEdge(alpha, "file", fileEdge, projects, "file") }},
		{"RenameEdge in", func() error { return fs.RenameEdge(projects, "alpha", edge, alpha, "moved") }},
		{"SetTime", func() error { return fs.SetTime(projects, &now, nil) }},
	} {
		refusal = tc.mutate()
		if !errors.Is(refusal, nfs4.Error(nfs4.NFS4ERR_ROFS)) {
			t.Errorf("%s above the export: %v, want NFS4ERR_ROFS", tc.op, refusal)
		}
	}
	if got := fs.ClassifyMutation(nfs4.OP_SETATTR, refusal); got != MutationNotApplied {
		t.Errorf("a refusal above the export classified %d, want not applied", got)
	}
	if names := listNames(t, inner, projects); !slices.Equal(names, []string{"alpha", "other"}) {
		t.Errorf("backend /projects holds %q after the refused changes", names)
	}

	if _, err := fs.Mkdir(alpha, "dir"); err != nil {
		t.Fatalf("Mkdir in the export: %v", err)
	}
	if err := fs.SetTime(alpha, &now, nil); err != nil {
		t.Fatalf("SetTime of the export: %v", err)
	}
}

// Two exports under one directory share it: it lists both, and the
// sibling between them stays hidden.
func TestExportedTernVFSSiblings(t *testing.T) {
	inner := exportTree(t)
	if err := os.Mkdir(filepath.Join(inner.root, "projects/beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	inner = NewLocalTernVFS(inner.root)
	fs, err := NewExportedTernVFS(inner, []string{"/projects/alpha", "/projects/beta"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects := lookupPath(t, fs, "/projects")
	if got := listNames(t, fs, projects); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Errorf("Readdir /projects = %q, want [alpha beta]", got)
	}
	if _, err := fs.Lookup(projects, "other"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lookup other: %v, want not exist", err)
	}
}

// A directory that replaces one on the way down to an export is hidden,
// with everything under it, and so is the one it replaced at its new name.
func TestExportedTernVFSReplacedAncestor(t *testing.T) {
	inner := exportTree(t)
	fs, err := NewExportedTernVFS(inner, []string{"/projects/alpha"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := inner.RootID()
	edge, err := inner.LookupEdge(root, "projects")
	if err != nil {
		t.Fatal(err)
	}
	if err := inner.RenameEdge(root, "projects", edge, root, "projects-old"); err != nil {
		t.Fatal(err)
	}
	replacement, err := inner.Mkdir(root, "projects")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inner.Mkdir(replacement, "alpha"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"projects", "projects-old"} {
		if _, err := fs.Lookup(root, name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Lookup %s: %v, want not exist", name, err)
		}
		if _, err := fs.LookupEdge(root, name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("LookupEdge %s: %v, want not exist", name, err)
		}
	}
	if got := listNames(t, fs, root); len(got) != 0 {
		t.Errorf("Readdir / = %q, want nothing", got)
	}
}

func TestExportedTernVFSLookupParentAfterMove(t *testing.T) {
	inner := exportTree(t)
	fs, err := NewExportedTernVFS(inner, []string{"/projects/alpha", "/top"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects := lookupPath(t, fs, "/projects")
	top := lookupPath(t, fs, "/top")
	for _, tc := range []struct {
		parent InodeID
		name   string
	}{{projects, "alpha"}, {fs.RootID(), "projects"}} {
		edge, err := inner.LookupEdge(tc.parent, tc.name)
		if err != nil {
			t.Fatal(err)
		}
		if err := inner.RenameEdge(tc.parent, tc.name, edge, top, tc.name); err != nil {
			t.Fatal(err)
		}
		if parent, err := fs.LookupParent(edge.ID); err != nil || parent != tc.parent {
			t.Errorf("LookupParent of moved %s = %#x, %v, want %#x", tc.name, parent, err, tc.parent)
		}
	}
}

func TestCheckExports(t *testing.T) {
	for _, tc := range []struct {
		exports []string
		want    string // empty if accepted
	}{
		{[]string{"/"}, ""},
		{[]string{"/projects/alpha", "/projects/beta", "/top"}, ""},
		{[]string{"/projects/alp", "/projects/alpha"}, ""},
		{[]string{"projects"}, `export "projects" is not an absolute path`},
		{[]string{"/projects/"}, `export "/projects/" is not an absolute path`},
		{[]string{"/top", "/top"}, `export "/top" is listed twice`},
		{[]string{"/projects", "/projects/alpha"}, `export "/projects/alpha" is inside export "/projects"`},
		{[]string{"/projects/alpha", "/projects"}, `export "/projects/alpha" is inside export "/projects"`},
		{[]string{"/top", "/"}, `export "/top" is inside export "/"`},
	} {
		err := CheckExports(tc.exports)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("CheckExports(%q) = %v, want %q", tc.exports, err, tc.want)
		}
	}
}

// Each export must resolve to a directory, through directories only.
func TestExportedTernVFSRejected(t *testing.T) {
	inner := exportTree(t)
	if err := os.Symlink("projects", filepath.Join(inner.root, "link")); err != nil {
		t.Fatal(err)
	}
	inner = NewLocalTernVFS(inner.root)
	for _, tc := range []struct{ export, want string }{
		{"/projects/missing", "export /projects/missing: looking up /projects/missing"},
		{"/projects/alpha/file", "export /projects/alpha/file: /projects/alpha/file is not a directory"},
		{"/link/alpha", "export /link/alpha: /link is a symlink"},
		{"/projects/alpha/", `export "/projects/alpha/" is not an absolute path`},
	} {
		_, err := NewExportedTernVFS(inner, []string{tc.export}, nil)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("export %q: %v, want an error starting %q", tc.export, err, tc.want)
		}
	}
}
