// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// Every operation that gives out a filehandle signs it for the export the
// compound reached the inode through, and PUTFH refuses a handle the
// server did not give out.
func TestSignedFilehandles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	for _, dir := range []string{"projects/alpha", "projects/beta", "hidden"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "projects/alpha/file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	inner := vfs.NewLocalTernVFS(root)
	fs, err := vfs.NewExportedTernVFS(inner, []string{"/projects/alpha", "/projects/beta"}, nil, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	_, addr, cleanup := startTestServerWithVFS(t, fs)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)

	// handleAfter runs ops from the filehandle start, or from the root
	// without one, and returns the current filehandle after them.
	handleAfter := func(start []byte, ops func(w *nfs4.COMPOUND4argsWriter)) []byte {
		t.Helper()
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
			if start == nil {
				w.AppendArgarray_Putrootfh()
			} else {
				putfhOp(w, start)
			}
			if ops != nil {
				ops(w)
			}
			w.AppendArgarray_Getfh()
		})
		xid++
		iter := expectOK(t, res)
		var last nfs4.NfsResop4Entry
		for iter.Next() {
			last = iter.Resarray()
		}
		return bytes.Clone(last.Value().AsGETFH4resEntry().Value().AsGETFH4resok().Object().Data())
	}
	lookup := func(names ...string) func(w *nfs4.COMPOUND4argsWriter) {
		return func(w *nfs4.COMPOUND4argsWriter) {
			for _, name := range names {
				lookupOp(w, name)
			}
		}
	}
	// wantHandle checks that fh is the signed handle of id in export.
	wantHandle := func(what string, fh []byte, id, export vfs.InodeID) {
		t.Helper()
		if want := fs.AppendHandle(nil, id, export); !bytes.Equal(fh, want) {
			t.Errorf("handle of %s: %x, want %x", what, fh, want)
		}
	}
	inodeAt := func(path ...string) vfs.InodeID {
		t.Helper()
		id := inner.RootID()
		for _, name := range path {
			var err error
			if id, err = inner.Lookup(id, name); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	projects, alpha, beta := inodeAt("projects"), inodeAt("projects", "alpha"), inodeAt("projects", "beta")
	file := inodeAt("projects", "alpha", "file")

	wantHandle("the root", handleAfter(nil, nil), inner.RootID(), 0)
	projectsFH := handleAfter(nil, lookup("projects"))
	wantHandle("a directory above the exports", projectsFH, projects, 0)
	alphaFH := handleAfter(nil, lookup("projects", "alpha"))
	wantHandle("an export's root", alphaFH, alpha, alpha)
	fileFH := handleAfter(nil, lookup("projects", "alpha", "file"))
	wantHandle("a file looked up from the root", fileFH, file, alpha)

	wantHandle("a file looked up from a handle", handleAfter(alphaFH, lookup("file")), file, alpha)
	wantHandle("an export's root looked up from above", handleAfter(projectsFH, lookup("beta")), beta, beta)
	wantHandle("the parent of an export's root", handleAfter(alphaFH, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Lookupp()
	}), projects, 0)
	wantHandle("a restored handle", handleAfter(fileFH, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Savefh()
		w.AppendArgarray_Putrootfh()
		w.AppendArgarray_Restorefh()
	}), file, alpha)

	madeFH := handleAfter(alphaFH, func(w *nfs4.COMPOUND4argsWriter) { mkdirOp(w, "made") })
	wantHandle("a created directory", madeFH, inodeAt("projects", "alpha", "made"), alpha)

	openedFH := handleAfter(alphaFH, func(w *nfs4.COMPOUND4argsWriter) {
		ow := w.AppendArgarray_Open()
		ow.SetShareAccess(nfs4.OPEN4_SHARE_ACCESS_READ)
		ow.SetShareDeny(nfs4.OPEN4_SHARE_DENY_NONE)
		ow.Resume(ow.StartOwner().SetClientid(clientID).SetOwner([]byte("owner")).Finish())
		ow.SetOpenhow_Default(nfs4.OPEN4_NOCREATE)
		ow.Resume(ow.SetClaim_Null().SetData([]byte("file")).Finish())
		w.Resume(ow.Finish())
	})
	wantHandle("an opened file", openedFH, file, alpha)

	// The FILEHANDLE attribute is the same handle, from GETATTR and from
	// READDIR, in an export and above the exports.
	filehandleAttr := func(w interface {
		StartAttrRequest() nfs4.Bitmap4Writer
		Resume([]byte)
	}) {
		bits := w.StartAttrRequest()
		bits.AppendData(1 << nfs4.FATTR4_FILEHANDLE)
		w.Resume(bits.Finish())
	}
	wantAttr := func(what string, attrVals []byte, id, export vfs.InodeID) {
		t.Helper()
		if len(attrVals) < 4 || int(binary.BigEndian.Uint32(attrVals)) != len(attrVals)-4 {
			t.Errorf("FILEHANDLE of %s: malformed attribute %x", what, attrVals)
			return
		}
		wantHandle(what, attrVals[4:], id, export)
	}
	res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
		putfhOp(w, fileFH)
		gw := w.AppendArgarray_Getattr()
		filehandleAttr(&gw)
		w.Resume(gw.Finish())
	})
	xid++
	iter := expectOK(t, res)
	nextOp(t, &iter) // PUTFH
	wantAttr("a file by GETATTR", nextOp(t, &iter).Value().AsGETATTR4resEntry().Value().AsGETATTR4resok().ObjAttributes().AttrVals().Data(), file, alpha)

	listed := func(dirFH []byte) map[string][]byte {
		t.Helper()
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
			putfhOp(w, dirFH)
			rw := w.AppendArgarray_Readdir()
			rw.SetDircount(4096)
			rw.SetMaxcount(8192)
			filehandleAttr(&rw)
			w.Resume(rw.Finish())
		})
		xid++
		iter := expectOK(t, res)
		nextOp(t, &iter) // PUTFH
		reply := nextOp(t, &iter).Value().AsREADDIR4resEntry().Value().AsREADDIR4resok().Reply()
		attrs := make(map[string][]byte)
		if reply.EntriesPresent() != nfs4.TRUE {
			return attrs
		}
		for entry := reply.Entries(); ; {
			e := entry.AsEntry4()
			attrs[string(e.Name().Data())] = bytes.Clone(e.Attrs().AttrVals().Data())
			if e.NextentryPresent() != nfs4.TRUE {
				return attrs
			}
			entry = e.Nextentry()
		}
	}
	wantAttr("a file by READDIR", listed(alphaFH)["file"], file, alpha)
	above := listed(projectsFH)
	wantAttr("an export's root by READDIR", above["alpha"], alpha, alpha)
	wantAttr("another export's root by READDIR", above["beta"], beta, beta)

	// A handle the server did not give out.
	putfhStatus := func(fh []byte) uint32 {
		t.Helper()
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) { putfhOp(w, fh) })
		xid++
		return res.Status()
	}
	forged := bytes.Clone(fileFH)
	copy(forged, vfs.InodeIDToFH(inodeAt("hidden")))
	for _, tc := range []struct {
		what   string
		fh     []byte
		status uint32
	}{
		{"a bare inode id", vfs.InodeIDToFH(file), nfs4.NFS4ERR_BADHANDLE},
		{"a handle with another inode id", forged, nfs4.NFS4ERR_BADHANDLE},
		{"a signed handle of a hidden directory", fs.AppendHandle(nil, inodeAt("hidden"), 0), nfs4.NFS4ERR_STALE},
	} {
		if status := putfhStatus(tc.fh); status != tc.status {
			t.Errorf("PUTFH of %s: %s, want %s", tc.what, nfs4.Nfsstat4Name(status), nfs4.Nfsstat4Name(tc.status))
		}
	}
	if status := putfhStatus(fileFH[:12]); status != nfs4.NFS4ERR_BADHANDLE {
		t.Errorf("PUTFH of a handle of no known size: %s, want NFS4ERR_BADHANDLE", nfs4.Nfsstat4Name(status))
	}
}
