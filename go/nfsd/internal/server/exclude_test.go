// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// A client does not see an excluded directory in its parent, and every
// operation that names it gets NFS4ERR_ACCESS and changes nothing.
func TestExcludedDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	for _, dir := range []string{"private", "public"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	inner := &visibilityFailureVFS{LocalTernVFS: vfs.NewLocalTernVFS(root)}
	secret := bytes.Repeat([]byte{1}, vfs.MinHandleSecretSize)
	fs, err := vfs.NewExportedTernVFS(inner, []string{"/"}, []string{"/private"}, secret)
	if err != nil {
		t.Fatal(err)
	}
	private, err := inner.Lookup(inner.RootID(), "private")
	if err != nil {
		t.Fatal(err)
	}
	srv, addr, cleanup := startTestServerWithVFS(t, fs)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)

	rootFH := fs.AppendHandle(nil, inner.RootID(), inner.RootID())
	if got := collectReaddirNames(t, conn, &xid, rootFH); !slices.Equal(got, []string{"file", "public"}) && !slices.Equal(got, []string{"public", "file"}) {
		t.Errorf("READDIR / = %q, want file and public", got)
	}

	// status runs ops from the root and returns the compound's status.
	status := func(ops func(w *nfs4.COMPOUND4argsWriter)) uint32 {
		t.Helper()
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
			w.AppendArgarray_Putrootfh()
			ops(w)
		})
		xid++
		return res.Status()
	}
	rename := func(oldName, newName string) func(w *nfs4.COMPOUND4argsWriter) {
		return func(w *nfs4.COMPOUND4argsWriter) {
			w.AppendArgarray_Savefh()
			rw := w.AppendArgarray_Rename()
			rw.Resume(rw.StartOldname().SetData([]byte(oldName)).Finish())
			rw.Resume(rw.StartNewname().SetData([]byte(newName)).Finish())
			w.Resume(rw.Finish())
		}
	}
	for _, tc := range []struct {
		what string
		ops  func(w *nfs4.COMPOUND4argsWriter)
	}{
		{"LOOKUP", func(w *nfs4.COMPOUND4argsWriter) { lookupOp(w, "private") }},
		{"CREATE", func(w *nfs4.COMPOUND4argsWriter) { mkdirOp(w, "private") }},
		{"REMOVE", func(w *nfs4.COMPOUND4argsWriter) {
			rw := w.AppendArgarray_Remove()
			rw.Resume(rw.StartTarget().SetData([]byte("private")).Finish())
			w.Resume(rw.Finish())
		}},
		{"RENAME away", rename("private", "renamed")},
		{"RENAME of a directory over", rename("public", "private")},
		{"RENAME of a file over", rename("file", "private")},
	} {
		if got := status(tc.ops); got != nfs4.NFS4ERR_ACCESS {
			t.Errorf("%s: %s, want NFS4ERR_ACCESS", tc.what, nfs4.Nfsstat4Name(got))
		}
	}
	if got, _, _, _ := openFileForOwner(t, conn, &xid, clientID, "creator", "private",
		nfs4.OPEN4_SHARE_ACCESS_BOTH, true, false); got != nfs4.NFS4ERR_ACCESS {
		t.Errorf("OPEN creating a file: %s, want NFS4ERR_ACCESS", nfs4.Nfsstat4Name(got))
	}

	// A handle from before the directory was excluded is revoked.
	res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
		putfhOp(w, fs.AppendHandle(nil, private, inner.RootID()))
	})
	xid++
	if got := res.Status(); got != nfs4.NFS4ERR_STALE {
		t.Errorf("PUTFH of the excluded directory: %s, want NFS4ERR_STALE", nfs4.Nfsstat4Name(got))
	}

	// Join the connection handler before reading the backend's state.
	cleanup()
	if inner.constructs != 0 {
		t.Errorf("the refused OPEN constructed %d backend transients", inner.constructs)
	}
	if n := len(srv.stagingStore.Entries()); n != 0 {
		t.Errorf("the refused OPEN left %d staging entries", n)
	}
	if got, err := inner.Lookup(inner.RootID(), "private"); err != nil || got != private {
		t.Errorf("/private is now inode %v, %v; was %v", got, err, private)
	}
	for _, name := range []string{"public", "file"} {
		if _, err := inner.Lookup(inner.RootID(), name); err != nil {
			t.Errorf("/%s: %v", name, err)
		}
	}
}
