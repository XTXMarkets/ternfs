// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/XTXMarkets/ternfs/go/msgs"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/testutil"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

func TestReaddirSkipsHiddenExportPages(t *testing.T) {
	root := t.TempDir()
	for i := range 50 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("dir-%02d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inner := vfs.NewLocalTernVFS(root)
	// Export only the last directory in the backend's hash order, leaving
	// several complete pages hidden before the one visible entry.
	var name string
	for cursor := uint64(0); ; {
		entries, next, err := inner.Readdir(inner.RootID(), cursor)
		if err != nil {
			t.Fatal(err)
		}
		name = entries[len(entries)-1].Name
		if next == 0 {
			break
		}
		cursor = next
	}
	fs, err := vfs.NewExportedTernVFS(inner, []string{"/" + name}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entries, next, err := fs.Readdir(fs.RootID(), 0); err != nil || len(entries) != 0 || next == 0 {
		t.Fatalf("first backend page: %v, next %d, err %v; want empty with a continuation", entries, next, err)
	}
	_, addr, cleanup := startTestServerWithVFS(t, fs)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()

	res := sendCompound(t, conn, 1, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Putrootfh()
		rw := w.AppendArgarray_Readdir()
		rw.SetDircount(4096)
		rw.SetMaxcount(4096)
		bits := rw.StartAttrRequest()
		rw.Resume(bits.Finish())
		w.Resume(rw.Finish())
	})
	iter := expectOK(t, res)
	nextOp(t, &iter) // PUTROOTFH
	reply := nextOp(t, &iter).Value().AsREADDIR4resEntry().Value().AsREADDIR4resok().Reply()
	if reply.Eof() != nfs4.TRUE || reply.EntriesPresent() != nfs4.TRUE {
		t.Fatal("READDIR must return the exported entry and EOF")
	}
	entry := reply.Entries().AsEntry4()
	if string(entry.Name().Data()) != name || entry.NextentryPresent() != nfs4.FALSE {
		t.Fatalf("READDIR returned %q, next entry %d; want only %q", entry.Name().Data(), entry.NextentryPresent(), name)
	}
}

// pagedVFS serves a large directory in MTU-bounded pages, like
// RemoteTernVFS: each page decodes fresh names, and every entry has a name of
// the maximum length.
type pagedVFS struct {
	vfs.TernVFS
	entries int
	sample  func()
	stats   atomic.Int32
}

func (fs *pagedVFS) Readdir(dir vfs.InodeID, start uint64) ([]vfs.DirEntry, uint64, error) {
	if dir != fs.RootID() {
		return fs.TernVFS.Readdir(dir, start)
	}
	fs.sample()
	per := msgs.MAX_UDP_MTU / (8 + 8 + 1 + maxTernNameLength + 8)
	first := max(int(start), 3)
	var page []vfs.DirEntry
	for hash := first; hash < first+per && hash < fs.entries+3; hash++ {
		name := fmt.Sprintf("%0*d", maxTernNameLength, hash)
		page = append(page, vfs.DirEntry{Name: name, ID: vfs.MakeInodeID(vfs.InodeTypeFile, uint64(hash)), NameHash: uint64(hash)})
	}
	next := uint64(first + per)
	if int(next) >= fs.entries+3 {
		next = 0
	}
	return page, next, nil
}

func (fs *pagedVFS) Stat(id vfs.InodeID) (vfs.NodeInfo, error) {
	if id.Type() != vfs.InodeTypeFile {
		return fs.TernVFS.Stat(id)
	}
	if fs.stats.Add(1)%16 == 0 {
		fs.sample()
	}
	return vfs.NodeInfo{Size: uint64(id)}, nil
}

// READDIR of a large directory prepares its page within the work it reserved,
// returns the largest page that fits, and continues from its last cookie.
func TestReaddirPreparationWithinReservation(t *testing.T) {
	fs := &pagedVFS{TernVFS: vfs.NewLocalTernVFS(t.TempDir()), entries: 12000}
	srv, err := NewServer(fs, newTestStaging(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetOwner("nobody", "nogroup")
	ts := connectionSession(t, srv)
	sess := srv.sessions.lookup(ts.id)
	sess.maxResp = 1 << 20
	readdir := func(cookie uint64) func(w *nfs4.COMPOUND4argsWriter) {
		return func(w *nfs4.COMPOUND4argsWriter) {
			w.AppendArgarray_Putrootfh()
			r := w.AppendArgarray_Readdir()
			r.SetCookie(cookie)
			r.SetMaxcount(1 << 20)
			r.SetDircount(1 << 20)
			bits := r.StartAttrRequest()
			bits.AppendData(supportedAttrs0)
			bits.AppendData(supportedAttrs1)
			bits.AppendData(supportedAttrs2)
			r.Resume(bits.Finish())
			w.Resume(r.Finish())
		}
	}
	wire := admissionSequence(buildCompoundBody(nil, readdir(0)), ts, 0, 1, false)
	req, err := parseRPCCall(rpcCallForTest(1, procCompound, wire))
	if err != nil {
		t.Fatal(err)
	}
	if !req.acquireReplyWork(srv) {
		t.Fatal("work admission")
	}
	var stats runtime.MemStats
	live := func() int {
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return int(stats.HeapAlloc)
	}
	// Peak retained heap during preparation, against the reservation the call
	// actually holds. Samples follow a full collection, so only reachable
	// allocations count.
	base, peak := live(), 0
	fs.sample = func() { peak = max(peak, live()-base) }
	reply := srv.safeHandleCompound(req, "readdir-peak")
	work := req.replyWork.charge
	res, err := parseCompoundReply(reply)
	if err != nil {
		t.Fatal(err)
	}
	reply = nil
	req.releaseReply()
	admissionStatus(t, res, nfs4.NFS4_OK, nfs4.OP_SEQUENCE, nfs4.OP_PUTROOTFH, nfs4.OP_READDIR)
	if peak == 0 || peak > work {
		t.Fatalf("READDIR preparation retained %d bytes, reservation %d", peak, work)
	}
	// The READDIR-specific obligation is the writer plus its explicit allowance;
	// it does not rely on the multiplier's general slack.
	if allowance := int(sess.maxResp) + readdirPrepareBytes; peak > allowance+allowance/8 {
		t.Fatalf("READDIR preparation retained %d bytes, allowance %d", peak, allowance)
	}
	t.Logf("peak %d, writer+allowance %d, reservation %d", peak, int(sess.maxResp)+readdirPrepareBytes, work)

	// The streamed page is the exact largest prefix and continues correctly.
	it := res.Resarray()
	it.Next()
	it.Next()
	it.Next()
	ok := it.Resarray().Value().AsREADDIR4resEntry().Value().AsREADDIR4resok()
	entrySize := 4 + 8 + 4 + maxTernNameLength + 1 + 16 + 4 + 312 + 4
	want := (min(1<<20, int(sess.maxResp)-rpcAcceptedHeaderSize-8-60-8-8) - readdirResokOverhead) / entrySize
	got, last := 0, uint64(0)
	if ok.Reply().Eof() != nfs4.FALSE {
		t.Fatal("partial page reported EOF")
	}
	for e := ok.Reply().Entries(); e.Disc() == nfs4.TRUE; {
		entry := e.AsEntry4()
		if entry.Cookie() != uint64(got+3) || len(entry.Name().Data()) != maxTernNameLength {
			t.Fatalf("entry %d cookie %d", got, entry.Cookie())
		}
		last = entry.Cookie()
		got++
		e = entry.Nextentry()
	}
	if got < want-1 || got > want {
		t.Fatalf("page has %d entries, want about %d", got, want)
	}
	wire = admissionSequence(buildCompoundBody(nil, readdir(last)), ts, 0, 2, false)
	_, res = admissionRequest(t, srv, wire, 2, nil)
	admissionStatus(t, res, nfs4.NFS4_OK, nfs4.OP_SEQUENCE, nfs4.OP_PUTROOTFH, nfs4.OP_READDIR)
	it = res.Resarray()
	it.Next()
	it.Next()
	it.Next()
	ok = it.Resarray().Value().AsREADDIR4resEntry().Value().AsREADDIR4resok()
	if e := ok.Reply().Entries(); e.Disc() != nfs4.TRUE || e.AsEntry4().Cookie() != last+1 {
		t.Fatal("continuation did not resume after the last cookie")
	}
	if a := srv.sessions.accounting(); a.WorkBytes != 0 || a.WorkReplies != 0 {
		t.Fatalf("READDIR work not released %+v", a)
	}
}

// readdirHandle is a READDIR entry's filehandle and fileid.
type readdirHandle struct {
	fh     []byte
	fileid uint64
}

// readdirHandles lists the root directory in one READDIR and returns each
// entry's filehandle and fileid.
func readdirHandles(t *testing.T, conn net.Conn, xid *uint32) map[string]readdirHandle {
	t.Helper()
	res := sendCompound(t, conn, *xid, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Putrootfh()
		r := w.AppendArgarray_Readdir()
		r.SetDircount(4096)
		r.SetMaxcount(8192)
		bits := r.StartAttrRequest()
		bits.AppendData(1<<nfs4.FATTR4_FILEHANDLE | 1<<nfs4.FATTR4_FILEID)
		r.Resume(bits.Finish())
		w.Resume(r.Finish())
	})
	*xid++
	iter := expectOK(t, res)
	nextOp(t, &iter)
	ok := nextOp(t, &iter).Value().AsREADDIR4resEntry().Value().AsREADDIR4resok()
	entries := map[string]readdirHandle{}
	reply := ok.Reply()
	if reply.EntriesPresent() != nfs4.TRUE {
		return entries
	}
	for e := reply.Entries().AsEntry4(); ; e = e.Nextentry().AsEntry4() {
		// FILEHANDLE is an 8-byte opaque, then FILEID.
		data := e.Attrs().AttrVals().Data()
		if len(data) != 4+8+8 {
			t.Fatalf("READDIR attributes of %q are %d bytes", e.Name().Data(), len(data))
		}
		entries[string(e.Name().Data())] = readdirHandle{
			fh:     append([]byte(nil), data[4:12]...),
			fileid: binary.BigEndian.Uint64(data[12:]),
		}
		if e.NextentryPresent() != nfs4.TRUE {
			break
		}
	}
	return entries
}

// READDIR during the upload agrees with LOOKUP: the writer's client gets
// the staging inode's fileid and filehandle for the name, and another
// client those of the inode the name holds.
func TestReaddirDuringUploadReportsStagingInode(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	otherConn, otherXID, _ := f.otherClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	mine := readdirHandles(t, conn, xid)["doc"]
	if !bytes.Equal(mine.fh, vfs.InodeIDToFH(stagingID)) || mine.fileid != stagingID.Fileid() {
		t.Fatalf("writer's READDIR during the upload: %x fileid %d, want the staging inode %v", mine.fh, mine.fileid, stagingID)
	}
	placeholder, _ := vfs.FHToInodeID(fh)
	theirs := readdirHandles(t, otherConn, otherXID)["doc"]
	if !bytes.Equal(theirs.fh, fh) || theirs.fileid != placeholder.Fileid() {
		t.Fatalf("other client's READDIR during the upload: %x fileid %d, want %v", theirs.fh, theirs.fileid, placeholder)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("CLOSE %s", nfs4.Nfsstat4Name(got))
	}
}

// A write OPEN of the handle the client learned from READDIR alone during
// the upload waits for the CLOSE and opens the published inode: READDIR
// records the name, which a write OPEN by handle publishes at.
func TestWriteOpenOfReaddirHandleDuringUpload(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	handle := readdirHandles(t, conn, xid)["doc"].fh
	if !bytes.Equal(handle, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("READDIR during the upload returned %x, want the staging inode %v", handle, stagingID)
	}
	writing := openByHandleAsync(t, conn, xid, f.clientID, "writer", handle, nfs4.OPEN4_SHARE_ACCESS_BOTH)
	testutil.AssertBlocked(t, writing, "write OPEN of the READDIR handle")
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("CLOSE %s", nfs4.Nfsstat4Name(got))
	}
	write := testutil.AwaitValue(t, writing, "the write OPEN")
	if write.status != nfs4.NFS4_OK || !bytes.Equal(write.fh, handle) {
		t.Fatalf("write OPEN %s %x", nfs4.Nfsstat4Name(write.status), write.fh)
	}
	writeFileAt(t, conn, xid, handle, write.sid, 0, []byte("SAVED"))
	closeFile(t, conn, xid, handle, write.sid)
	mustPublished(t, f.fs.TernVFS, "doc", "SAVED")
}
