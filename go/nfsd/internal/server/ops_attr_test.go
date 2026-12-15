// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/testutil"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

func TestAccessAboveExport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(filepath.Join(root, "projects/alpha/subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	fs, err := vfs.NewExportedTernVFS(vfs.NewLocalTernVFS(root), []string{"/projects/alpha"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(fs, newTestStaging(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup := serveTestServer(t, srv)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	setupClient(t, conn, &xid)

	const read = nfs4.ACCESS4_READ | nfs4.ACCESS4_LOOKUP
	const all = read | nfs4.ACCESS4_MODIFY | nfs4.ACCESS4_EXTEND | nfs4.ACCESS4_DELETE
	for _, tc := range []struct {
		path []string
		want uint32
	}{
		{nil, read},
		{[]string{"projects"}, read},
		{[]string{"projects", "alpha"}, all},
		{[]string{"projects", "alpha", "subdir"}, all},
	} {
		res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
			w.AppendArgarray_Putrootfh()
			for _, name := range tc.path {
				lw := w.AppendArgarray_Lookup()
				lw.Resume(lw.StartObjname().SetData([]byte(name)).Finish())
				w.Resume(lw.Finish())
			}
			aw := w.AppendArgarray_Access()
			aw.SetAccess(all)
		})
		xid++
		iter := expectOK(t, res)
		nextOp(t, &iter) // PUTROOTFH
		for range tc.path {
			nextOp(t, &iter) // LOOKUP
		}
		ok := nextOp(t, &iter).Value().AsACCESS4resEntry().Value().AsACCESS4resok()
		if ok.Supported() != all || ok.Access() != tc.want {
			t.Errorf("ACCESS %v: supported %#x, granted %#x; want %#x, %#x",
				tc.path, ok.Supported(), ok.Access(), all, tc.want)
		}
	}
}

// A backend that does not answer a GETATTR in time gets DELAY, not IO.
// Linux closes a read open with PUTFH GETATTR CLOSE and forgets the
// stateid when that compound fails with IO, so an IO answer would leave the
// open registered for as long as the client renews its lease. On DELAY the
// client retries the whole compound, and the CLOSE runs once the backend
// answers.
func TestGetattrBackendTimeoutDelaysCloseCompound(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, _ := f.writer(t, "doc", "saved")
	mustCloseStatus(t, f, fh, sid, nfs4.NFS4_OK, "publish")
	f.mustDrained(t, "after publish")

	status, rsid, rfh, _ := openFileForOwner(t, f.conn, f.xid, f.clientID, "reader", "doc", nfs4.OPEN4_SHARE_ACCESS_READ, false, false)
	if status != nfs4.NFS4_OK {
		t.Fatalf("reader OPEN %s", nfs4.Nfsstat4Name(status))
	}
	if n := f.srv.opens.StateCount(); n != 1 {
		t.Fatalf("%d opens after the read OPEN, want 1", n)
	}

	closeCompound := func() (uint32, []uint32) {
		res := sendCompound(t, f.conn, *f.xid, func(w *nfs4.COMPOUND4argsWriter) {
			putfhOp(w, rfh)
			gw := w.AppendArgarray_Getattr()
			bw := gw.StartAttrRequest()
			bw.AppendData(1<<nfs4.FATTR4_CHANGE | 1<<nfs4.FATTR4_SIZE)
			bw.AppendData(1 << (nfs4.FATTR4_TIME_MODIFY - 32))
			gw.Resume(bw.Finish())
			w.Resume(gw.Finish())
			caw := w.AppendArgarray_Close()
			setStateid(caw.OpenStateid(), rsid)
		})
		*f.xid++
		var ops []uint32
		iter := res.Resarray()
		for iter.Next() {
			ops = append(ops, iter.Resarray().Value().Disc())
		}
		return res.Status(), ops
	}

	f.fs.set(func() { f.fs.statTimeouts = 1 })
	status, ops := closeCompound()
	if status != nfs4.NFS4ERR_DELAY {
		t.Fatalf("close compound with the backend Stat timing out: %s (ops %v), want NFS4ERR_DELAY", nfs4.Nfsstat4Name(status), ops)
	}
	if n := f.srv.opens.StateCount(); n != 1 {
		t.Fatalf("%d opens after the delayed compound, want the read open kept", n)
	}

	status, ops = closeCompound()
	want := []uint32{nfs4.OP_PUTFH, nfs4.OP_GETATTR, nfs4.OP_CLOSE}
	if status != nfs4.NFS4_OK || fmt.Sprint(ops) != fmt.Sprint(want) {
		t.Fatalf("retried close compound: %s, ops %v, want NFS4_OK with %v", nfs4.Nfsstat4Name(status), ops, want)
	}
	f.mustDrained(t, "after the retried CLOSE")
}

// Files report the owner and group given to SetOwner, as they are.
func TestGetattrOwner(t *testing.T) {
	for _, test := range []struct {
		name        string
		user, group string
	}{
		{"names", "steve@localdomain", "universe@localdomain"},
		{"numeric", "10303", "10641"},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv, err := NewServer(vfs.NewLocalTernVFS(t.TempDir()), newTestStaging(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			srv.SetOwner(test.user, test.group)
			addr, cleanup := serveTestServer(t, srv)
			defer cleanup()
			conn := dial(t, addr)
			defer conn.Close()

			res := sendCompound(t, conn, 1, func(w *nfs4.COMPOUND4argsWriter) {
				w.AppendArgarray_Putrootfh()
				gw := w.AppendArgarray_Getattr()
				bw := gw.StartAttrRequest()
				bw.AppendData(0)
				bw.AppendData(1<<(nfs4.FATTR4_OWNER-32) | 1<<(nfs4.FATTR4_OWNER_GROUP-32))
				gw.Resume(bw.Finish())
				w.Resume(gw.Finish())
			})
			iter := expectOK(t, res)
			nextOp(t, &iter) // PUTROOTFH
			got := getAttrData(t, nextOp(t, &iter).Value().AsGETATTR4resEntry().Value().AsGETATTR4resok())
			if want := encodeString(encodeString(nil, test.user), test.group); !bytes.Equal(got, want) {
				t.Fatalf("owner and group = %q, want %q", got, want)
			}
		})
	}
}

// Directories and files report mode 0777 without the bits of the masks
// given to SetModeMasks, and a symlink reports 0777 whatever the masks.
func TestGetattrModeMasks(t *testing.T) {
	for _, test := range []struct {
		name              string
		dmask, fmask      uint32
		dirMode, fileMode uint32
	}{
		{"open", 0, 0, 0o777, 0o777},
		{"masked", 0o027, 0o137, 0o750, 0o640},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("file", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			srv, err := NewServer(vfs.NewLocalTernVFS(root), newTestStaging(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			srv.SetModeMasks(test.dmask, test.fmask)
			addr, cleanup := serveTestServer(t, srv)
			defer cleanup()
			conn := dial(t, addr)
			defer conn.Close()

			for i, want := range []struct {
				name string // in the root; "" is the root itself
				mode uint32
			}{
				{"", test.dirMode},
				{"file", test.fileMode},
				{"link", 0o777},
			} {
				res := sendCompound(t, conn, uint32(i+1), func(w *nfs4.COMPOUND4argsWriter) {
					w.AppendArgarray_Putrootfh()
					if want.name != "" {
						lw := w.AppendArgarray_Lookup()
						lw.Resume(lw.StartObjname().SetData([]byte(want.name)).Finish())
						w.Resume(lw.Finish())
					}
					gw := w.AppendArgarray_Getattr()
					bw := gw.StartAttrRequest()
					bw.AppendData(0)
					bw.AppendData(1 << (nfs4.FATTR4_MODE - 32))
					gw.Resume(bw.Finish())
					w.Resume(gw.Finish())
				})
				iter := expectOK(t, res)
				nextOp(t, &iter) // PUTROOTFH
				if want.name != "" {
					nextOp(t, &iter) // LOOKUP
				}
				got := getAttrData(t, nextOp(t, &iter).Value().AsGETATTR4resEntry().Value().AsGETATTR4resok())
				if len(got) != 4 || binary.BigEndian.Uint32(got) != want.mode {
					t.Errorf("mode of %q = %x, want %#o", want.name, got, want.mode)
				}
			}
		})
	}
}

// Setting the times of a directory above an export is refused with ROFS,
// the wrapper's error, not IO.
func TestSetattrTimesAboveExport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(filepath.Join(root, "projects/alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	fs, err := vfs.NewExportedTernVFS(vfs.NewLocalTernVFS(root), []string{"/projects/alpha"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(fs, newTestStaging(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup := serveTestServer(t, srv)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	setupClient(t, conn, &xid)

	fh := lookupFH(t, conn, &xid, "projects")
	if status := setMtimeStatus(t, conn, &xid, fh, [16]byte{}, 1_000_000); status != nfs4.NFS4ERR_ROFS {
		t.Errorf("SETATTR mtime of /projects: %s, want NFS4ERR_ROFS", nfs4.Nfsstat4Name(status))
	}
}

// A SETATTR of the mtime of the staging inode being published waits for the
// CLOSE, so that the CLOSE cannot restore older times over it. The published
// file has that mtime.
func TestSetattrTimesOfPublishingHandleWaits(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	handle := vfs.InodeIDToFH(stagingID)
	set := make(chan uint32, 1)
	go func() { set <- setMtimeStatus(t, conn, xid, handle, [16]byte{}, 1_000_000) }()
	testutil.AssertBlocked(t, set, "SETATTR of the publishing handle")
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("CLOSE %s", nfs4.Nfsstat4Name(got))
	}
	if got := testutil.AwaitValue(t, set, "the SETATTR"); got != nfs4.NFS4_OK {
		t.Fatalf("SETATTR %s", nfs4.Nfsstat4Name(got))
	}
	if published := mustPublished(t, f.fs.TernVFS, "doc", "saved"); published != stagingID {
		t.Fatalf("published %v, want the staging inode %v", published, stagingID)
	}
	if info, err := f.fs.TernVFS.Stat(stagingID); err != nil || info.Mtime.Unix() != 1_000_000 {
		t.Fatalf("published mtime %v %v, want the SETATTR's", info.Mtime, err)
	}
}
