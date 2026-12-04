// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"testing"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// An operation on a filehandle whose inode is gone answers STALE, which
// makes a client look the name up again; NOENT would say a name is missing.
func TestGoneInodeIsStale(t *testing.T) {
	addr, cleanup := startTestServer(t, t.TempDir())
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)

	gone := func(typ uint64) []byte { return vfs.InodeIDToFH(vfs.MakeInodeID(typ, 1<<40)) }
	file, dir, link := gone(vfs.InodeTypeFile), gone(vfs.InodeTypeDir), gone(vfs.InodeTypeSymlink)
	for _, tc := range []struct {
		op    string
		fh    []byte
		build func(w *nfs4.COMPOUND4argsWriter)
	}{
		{"GETATTR", file, func(w *nfs4.COMPOUND4argsWriter) {
			gw := w.AppendArgarray_Getattr()
			bw := gw.StartAttrRequest()
			bw.AppendData(1 << nfs4.FATTR4_SIZE)
			gw.Resume(bw.Finish())
			w.Resume(gw.Finish())
		}},
		{"VERIFY", file, func(w *nfs4.COMPOUND4argsWriter) {
			vw := w.AppendArgarray_Verify()
			vw.Resume(finishTestFattr(vw.StartObjAttributes(), attrMask{1 << nfs4.FATTR4_SIZE}, make([]byte, 8)))
			w.Resume(vw.Finish())
		}},
		{"READ", file, func(w *nfs4.COMPOUND4argsWriter) {
			rw := w.AppendArgarray_Read()
			rw.SetCount(1024)
		}},
		{"READDIR", dir, func(w *nfs4.COMPOUND4argsWriter) {
			rw := w.AppendArgarray_Readdir()
			rw.SetDircount(4096)
			rw.SetMaxcount(32768)
			bw := rw.StartAttrRequest()
			bw.AppendData(1 << nfs4.FATTR4_TYPE)
			rw.Resume(bw.Finish())
			w.Resume(rw.Finish())
		}},
		{"READLINK", link, func(w *nfs4.COMPOUND4argsWriter) { w.AppendArgarray_Readlink() }},
		{"LOOKUPP", dir, func(w *nfs4.COMPOUND4argsWriter) { w.AppendArgarray_Lookupp() }},
	} {
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
			putfhOp(w, tc.fh)
			tc.build(w)
		})
		xid++
		if res.Status() != nfs4.NFS4ERR_STALE {
			t.Errorf("%s of a gone inode: %s, want NFS4ERR_STALE", tc.op, nfs4.Nfsstat4Name(res.Status()))
		}
	}
	if status := setMtimeStatus(t, conn, &xid, file, [16]byte{}, 1_000_000); status != nfs4.NFS4ERR_STALE {
		t.Errorf("SETATTR mtime of a gone inode: %s, want NFS4ERR_STALE", nfs4.Nfsstat4Name(status))
	}
	if status, _, _ := openByHandle(t, conn, &xid, clientID, "reader", file, nfs4.OPEN4_SHARE_ACCESS_READ); status != nfs4.NFS4ERR_STALE {
		t.Errorf("read OPEN of a gone inode: %s, want NFS4ERR_STALE", nfs4.Nfsstat4Name(status))
	}
}
