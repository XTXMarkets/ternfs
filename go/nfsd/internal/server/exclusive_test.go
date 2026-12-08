// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/staging"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

func TestOpenExclusive4(t *testing.T) {
	root := t.TempDir()
	srv, addr, cleanup := startTestServerWithServer(t, root)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)
	verifier := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	status, state, fh, flags := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4_OK || flags&nfs4.OPEN4_RESULT_CONFIRM != 0 {
		t.Fatalf("create: %s, flags=%x", nfs4.Nfsstat4Name(status), flags)
	}
	retransmitNext(conn)
	status, replayState, replayFH, _ := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4_OK || replayState != state || !bytes.Equal(replayFH, fh) {
		t.Fatalf("OPEN replay changed its result: %s", nfs4.Nfsstat4Name(status))
	}
	publishedFH := lookupFH(t, conn, &xid, "file")
	if !bytes.Equal(publishedFH, fh) {
		t.Fatal("exclusive writer does not hold the published empty filehandle")
	}
	writeFileAt(t, conn, &xid, fh, state, 0, []byte("private"))
	if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || len(data) != 0 {
		t.Fatalf("published private bytes before CLOSE: %q, %v", data, err)
	}
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "owner", "file", [8]byte{9})
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("changed verifier: %s", nfs4.Nfsstat4Name(status))
	}
	status, dup, dupFH, _ := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4_OK || !bytes.Equal(dup[4:], state[4:]) || !bytes.Equal(dupFH, fh) ||
		binary.BigEndian.Uint32(dup[:4]) <= binary.BigEndian.Uint32(state[:4]) {
		t.Fatalf("duplicate create: %s, state=%x, fh=%x", nfs4.Nfsstat4Name(status), dup, dupFH)
	}
	state = dup
	if len(srv.stagingStore.Entries()) != 1 {
		t.Fatal("duplicate create allocated another writer")
	}
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "other-owner", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("another owner reused verifier: %s", nfs4.Nfsstat4Name(status))
	}
	if data, _ := readFileData(t, conn, &xid, fh, 0, 1024); string(data) != "private" {
		t.Fatalf("duplicate create lost private data: %q", data)
	}
	status, _ = closeFileResult(t, conn, &xid, fh, state)
	if status != nfs4.NFS4_OK {
		t.Fatalf("CLOSE: %s", nfs4.Nfsstat4Name(status))
	}
	if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(data) != "private" {
		t.Fatalf("published data: %q, %v", data, err)
	}
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("create after publication: %s", nfs4.Nfsstat4Name(status))
	}
	_, _ = openCreateFile(t, conn, &xid, clientID, "ordinary")
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "owner", "ordinary", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("create over ordinary writer: %s", nfs4.Nfsstat4Name(status))
	}
}

func TestExclusiveVerifierDoesNotFollowReplacement(t *testing.T) {
	addr, cleanup := startTestServer(t, t.TempDir())
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)
	verifier := [8]byte{1}
	status, state, fh, _ := openExclusiveFile(t, conn, &xid, clientID, "exclusive", "file", verifier)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	// Writers on one client share staging, so the replacement comes from
	// another client.
	otherConn := dial(t, addr)
	defer otherConn.Close()
	otherID := setupClientAs(t, otherConn, &xid, "replacement-client", [8]byte{2})
	status, other, otherFH, _ := openFileForOwner(t, otherConn, &xid, otherID, "replacement", "file",
		nfs4.OPEN4_SHARE_ACCESS_BOTH, false, false)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	writeFileAt(t, otherConn, &xid, otherFH, other, 0, []byte("replacement"))
	closeFile(t, otherConn, &xid, otherFH, other)
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "exclusive", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("verifier matched a replacement: %s", nfs4.Nfsstat4Name(status))
	}
	if data, _ := readFileData(t, conn, &xid, lookupFH(t, conn, &xid, "file"), 0, 1024); string(data) != "replacement" {
		t.Fatalf("retry altered the replacement: %q", data)
	}
	if status, _ := closeFileResult(t, conn, &xid, fh, state); status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
}

func TestExclusiveCreateRecovery(t *testing.T) {
	fs := vfs.NewLocalTernVFS(t.TempDir())
	stagingDir := t.TempDir()
	store, err := staging.NewLocalStore(stagingDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(fs, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup := serveTestServer(t, srv)
	conn := dial(t, addr)
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)
	verifier := [8]byte{8, 7, 6}
	status, state, fh, _ := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	writeFileAt(t, conn, &xid, fh, state, 0, []byte("checkpoint"))
	conn.Close()
	cleanup()
	staging.CloseFiles(t, store)

	recovered, err := staging.NewLocalStore(stagingDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.CloseFiles(t, recovered)
	srv, err = NewServer(fs, recovered, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup = serveTestServer(t, srv)
	defer cleanup()
	conn = dial(t, addr)
	defer conn.Close()
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "owner", "file", [8]byte{9})
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("changed verifier after restart: %s", nfs4.Nfsstat4Name(status))
	}
	status, _, _, _ = openExclusiveFile(t, conn, &xid, clientID, "other-owner", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("another owner reused verifier after restart: %s", nfs4.Nfsstat4Name(status))
	}
	status, state, restoredFH, flags := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
	if status != nfs4.NFS4_OK || !bytes.Equal(restoredFH, fh) {
		t.Fatalf("recovery: %s, fh=%x, want %x", nfs4.Nfsstat4Name(status), restoredFH, fh)
	}
	_ = flags
	if data, _ := readFileData(t, conn, &xid, fh, 0, 1024); string(data) != "checkpoint" {
		t.Fatalf("recovered data = %q", data)
	}
	if status, _ := closeFileResult(t, conn, &xid, fh, state); status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
}

func TestExclusiveSetattr(t *testing.T) {
	root := t.TempDir()
	fs := vfs.NewLocalTernVFS(root)
	store, err := staging.NewLocalStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.CloseFiles(t, store)
	srv, err := NewServer(fs, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup := serveTestServer(t, srv)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)
	status, state, fh, _ := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", [8]byte{1})
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	writeFileAt(t, conn, &xid, fh, state, 0, []byte("payload"))
	atime, mtime := time.Unix(1_600_000_000, 123), time.Unix(1_700_000_000, 456)
	mask := attrMask{1 << nfs4.FATTR4_SIZE,
		1<<(nfs4.FATTR4_MODE-32) | 1<<(nfs4.FATTR4_TIME_ACCESS_SET-32) | 1<<(nfs4.FATTR4_TIME_MODIFY_SET-32)}
	data := binary.BigEndian.AppendUint64(nil, 4)
	data = binary.BigEndian.AppendUint32(data, 0644)
	for _, stamp := range []time.Time{atime, mtime} {
		data = binary.BigEndian.AppendUint32(data, nfs4.SET_TO_CLIENT_TIME4)
		data = binary.BigEndian.AppendUint64(data, uint64(stamp.Unix()))
		data = binary.BigEndian.AppendUint32(data, uint32(stamp.Nanosecond()))
	}
	res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
		pw := w.AppendArgarray_Putfh()
		pw.Resume(pw.StartObject().SetData(fh).Finish())
		w.Resume(pw.Finish())
		sw := w.AppendArgarray_Setattr()
		setStateid(sw.Stateid(), state)
		sw.Resume(finishTestFattr(sw.StartObjAttributes(), mask, data))
		w.Resume(sw.Finish())
	})
	xid++
	iter := expectOK(t, res)
	nextOp(t, &iter)
	if got := parseBitmap(nextOp(t, &iter).Value().AsSETATTR4res().Attrsset()); got != mask {
		t.Fatalf("attrsset=%v, want %v", got, mask)
	}
	attrs := mutableAttrs(t, conn, &xid, fh)
	getTime := func(off int) time.Time {
		return time.Unix(int64(binary.BigEndian.Uint64(attrs[off:off+8])),
			int64(binary.BigEndian.Uint32(attrs[off+8:off+12])))
	}
	if binary.BigEndian.Uint64(attrs[8:16]) != 4 ||
		!getTime(16).Equal(atime) || !getTime(40).Equal(mtime) {
		t.Fatalf("staged attrs=%x", attrs)
	}
	if status, _ := closeFileResult(t, conn, &xid, fh, state); status != nfs4.NFS4_OK {
		t.Fatalf("CLOSE: %s", nfs4.Nfsstat4Name(status))
	}
	info, err := os.Stat(filepath.Join(root, "file"))
	if err != nil {
		t.Fatal(err)
	}
	st := info.Sys().(*syscall.Stat_t)
	if !info.ModTime().Equal(mtime) || !time.Unix(st.Atim.Sec, st.Atim.Nsec).Equal(atime) {
		t.Fatalf("published timestamps: %+v", info)
	}
	if data, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(data) != "payl" {
		t.Fatalf("published bytes=%q, %v", data, err)
	}
}

func TestExclusiveCreateRetryAfterLeaseExpiry(t *testing.T) {
	for _, write := range []bool{false, true} {
		for _, order := range []struct {
			name                string
			restart, sweepFirst bool
		}{
			{"same-server/sweep-before-register", false, true},
			{"same-server/sweep-after-adoption", false, false},
			{"restart/sweep-before-register", true, true},
		} {
			t.Run(map[bool]string{false: "no-write", true: "stable-write"}[write]+"/"+order.name, func(t *testing.T) {
				fs := vfs.NewLocalTernVFS(t.TempDir())
				stagingDir := t.TempDir()
				store, err := staging.NewLocalStore(stagingDir, nil)
				if err != nil {
					t.Fatal(err)
				}
				srv, err := NewServer(fs, store, nil)
				if err != nil {
					t.Fatal(err)
				}
				addr, cleanup := serveTestServer(t, srv)
				defer func() { cleanup() }()
				conn := dial(t, addr)
				defer func() { conn.Close() }()
				xid := uint32(1)
				clientID := setupClient(t, conn, &xid)
				oldIncarnation := incarnationForTest(t, srv, clientID)
				verifier := [8]byte{4, 3, 2, 1}
				status, state, fh, _ := openExclusiveFile(t, conn, &xid, clientID, "owner", "file", verifier)
				if status != nfs4.NFS4_OK {
					t.Fatal(nfs4.Nfsstat4Name(status))
				}
				if write {
					writeFileAt(t, conn, &xid, fh, state, 0, []byte("checkpoint"))
				}
				id := stagingIDForTest(t, store, state)
				awaitRequestHoldsReleased(t, srv)
				now := time.Now().Add(2 * leaseTime)
				srv.SetClock(func() time.Time { return now })
				if order.sweepFirst {
					srv.runLeaseSweep()
					assertRetiredStaging(t, store, id)
				} else {
					// The lease gate expires the incarnation and leaves its
					// opens and staging to the sweeper, as for a request
					// that holds a pathname lock.
					if expired, err := srv.decideExpired(oldIncarnation, false); err != nil || !expired {
						t.Fatalf("lapsed lease: expired=%v, err=%v", expired, err)
					}
				}
				if order.restart {
					conn.Close()
					cleanup()
					staging.CloseFiles(t, store)
					store, err = staging.NewLocalStore(stagingDir, nil)
					if err != nil {
						t.Fatal(err)
					}
					srv, err = NewServer(fs, store, nil)
					if err != nil {
						t.Fatal(err)
					}
					srv.SetClock(func() time.Time { return now })
					addr, cleanup = serveTestServer(t, srv)
					conn = dial(t, addr)
				}
				assertBound := func(what string, client uint64, retired bool) {
					t.Helper()
					meta, ok := store.GetMeta(id)
					if !ok || meta.ClientID != client || meta.Retired != retired {
						t.Fatalf("%s: staging %+v, ok=%v, want clientid %d, retired %v",
							what, meta, ok, client, retired)
					}
				}
				newClient := setupClient(t, conn, &xid)
				newIncarnation := incarnationForTest(t, srv, newClient)
				if newIncarnation == oldIncarnation {
					t.Fatal("expired lease reused its old incarnation")
				}
				assertBound("registration", oldIncarnation, order.sweepFirst)
				for _, retry := range []struct {
					owner    string
					verifier [8]byte
				}{{"owner", [8]byte{9}}, {"other-owner", verifier}} {
					status, _, _, _ = openExclusiveFile(t, conn, &xid, newClient, retry.owner, "file", retry.verifier)
					if status != nfs4.NFS4ERR_EXIST {
						t.Fatalf("retry by %s with verifier %x: %s",
							retry.owner, retry.verifier, nfs4.Nfsstat4Name(status))
					}
					assertBound("rejected retry", oldIncarnation, order.sweepFirst)
				}
				status, adopted, adoptedFH, _ := openExclusiveFile(t, conn, &xid, newClient, "owner", "file", verifier)
				if status != nfs4.NFS4_OK {
					t.Fatalf("retry after expiry: %s", nfs4.Nfsstat4Name(status))
				}
				if !bytes.Equal(adoptedFH, fh) {
					t.Fatal("retry changed the create's filehandle")
				}
				if len(store.Entries()) != 1 || stagingIDForTest(t, store, adopted) != id {
					t.Fatal("retry did not adopt the create's staging")
				}
				assertBound("adoption", newIncarnation, false)
				if !order.sweepFirst {
					// The sweep expires the old incarnation's open of the
					// staging, which no longer owns it.
					if len(srv.opens.ClientStates(oldIncarnation)) == 0 {
						t.Fatal("old incarnation's open was expired before the sweep")
					}
					srv.runLeaseSweep()
					if len(srv.opens.ClientStates(oldIncarnation)) != 0 {
						t.Fatal("sweep kept the old incarnation's open")
					}
					assertBound("sweep after adoption", newIncarnation, false)
				}
				want := "checkpoint"
				if write {
					if got, _ := readFileData(t, conn, &xid, adoptedFH, 0, 32); string(got) != want {
						t.Fatalf("retry lost acknowledged data: %q", got)
					}
				} else {
					want = "payload"
					writeFileAt(t, conn, &xid, adoptedFH, adopted, 0, []byte(want))
				}
				closeFile(t, conn, &xid, adoptedFH, adopted)
				if len(store.Entries()) != 0 {
					t.Fatal("CLOSE left staging")
				}
				if got, _ := readFileData(t, conn, &xid, lookupFH(t, conn, &xid, "file"), 0, 32); string(got) != want {
					t.Fatalf("published data = %q, want %q", got, want)
				}
				status, _, _, _ = openExclusiveFile(t, conn, &xid, newClient, "owner", "file", verifier)
				if status != nfs4.NFS4ERR_EXIST {
					t.Fatalf("retry after CLOSE: %s", nfs4.Nfsstat4Name(status))
				}
			})
		}
	}
}

// expireExclusiveCreate creates "file" as "owner" of a new "test-client"
// with access and an exclusive create mode, then lets the lease expire and
// sweeps, which retires the create's staging. It returns the expired
// incarnation, the staging inode and the filehandle.
func expireExclusiveCreate(
	t *testing.T, srv *Server, conn net.Conn, xid *uint32,
	access uint32, mode uint32, verifier [8]byte,
) (uint64, vfs.InodeID, []byte) {
	t.Helper()
	clientID := setupClient(t, conn, xid)
	incarnation := incarnationForTest(t, srv, clientID)
	status, state, fh, _ := openExclusiveFileWith(t, conn, xid, clientID, "owner", "file",
		access, mode, verifier)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	id := stagingIDForTest(t, srv.stagingStore, state)
	awaitRequestHoldsReleased(t, srv)
	now := time.Now().Add(2 * leaseTime)
	srv.SetClock(func() time.Time { return now })
	srv.runLeaseSweep()
	assertRetiredStaging(t, srv.stagingStore, id)
	return incarnation, id, fh
}

func TestExclusiveRetryAfterExpiryNeedsSameBoot(t *testing.T) {
	srv, addr, cleanup := startTestServerWithServer(t, t.TempDir())
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	verifier := [8]byte{5}
	oldClient, id, _ := expireExclusiveCreate(t, srv, conn, &xid,
		nfs4.OPEN4_SHARE_ACCESS_BOTH, nfs4.EXCLUSIVE4, verifier)
	rebooted := setupClientAs(t, conn, &xid, "test-client", [8]byte{1})
	status, _, _, _ := openExclusiveFile(t, conn, &xid, rebooted, "owner", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("retry from another boot: %s", nfs4.Nfsstat4Name(status))
	}
	if meta, ok := srv.stagingStore.GetMeta(id); !ok || meta.ClientID != oldClient || !meta.Retired {
		t.Fatalf("another boot's retry changed the create's staging: %+v, ok=%v", meta, ok)
	}
}

func TestExclusiveRetryAfterExpiryDoesNotFollowReplacement(t *testing.T) {
	srv, addr, cleanup := startTestServerWithServer(t, t.TempDir())
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	verifier := [8]byte{6}
	oldClient, id, _ := expireExclusiveCreate(t, srv, conn, &xid,
		nfs4.OPEN4_SHARE_ACCESS_BOTH, nfs4.EXCLUSIVE4, verifier)
	otherConn := dial(t, addr)
	defer otherConn.Close()
	otherID := setupClientAs(t, otherConn, &xid, "replacement-client", [8]byte{2})
	status, other, otherFH, _ := openFileForOwner(t, otherConn, &xid, otherID, "replacement", "file",
		nfs4.OPEN4_SHARE_ACCESS_BOTH, false, false)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	writeFileAt(t, otherConn, &xid, otherFH, other, 0, []byte("replacement"))
	closeFile(t, otherConn, &xid, otherFH, other)
	newClient := setupClient(t, conn, &xid)
	status, _, _, _ = openExclusiveFile(t, conn, &xid, newClient, "owner", "file", verifier)
	if status != nfs4.NFS4ERR_EXIST {
		t.Fatalf("verifier matched a replacement: %s", nfs4.Nfsstat4Name(status))
	}
	if meta, ok := srv.stagingStore.GetMeta(id); !ok || meta.ClientID != oldClient || !meta.Retired {
		t.Fatalf("retry over a replacement changed the create's staging: %+v, ok=%v", meta, ok)
	}
	if data, _ := readFileData(t, conn, &xid, lookupFH(t, conn, &xid, "file"), 0, 1024); string(data) != "replacement" {
		t.Fatalf("retry altered the replacement: %q", data)
	}
}

func TestExclusive41RetryAfterLeaseExpiry(t *testing.T) {
	srv, addr, cleanup := startTestServerWithServer(t, t.TempDir())
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()
	xid := uint32(1)
	verifier := [8]byte{7, 7}
	_, id, fh := expireExclusiveCreate(t, srv, conn, &xid,
		nfs4.OPEN4_SHARE_ACCESS_BOTH, nfs4.EXCLUSIVE4_1, verifier)
	newClient := setupClient(t, conn, &xid)
	status, adopted, adoptedFH, _ := openExclusiveFileWith(t, conn, &xid, newClient, "owner", "file",
		nfs4.OPEN4_SHARE_ACCESS_BOTH, nfs4.EXCLUSIVE4_1, verifier)
	if status != nfs4.NFS4_OK || !bytes.Equal(adoptedFH, fh) {
		t.Fatalf("retry after expiry: %s", nfs4.Nfsstat4Name(status))
	}
	meta, ok := srv.stagingStore.GetMeta(id)
	if !ok || meta.ClientID != incarnationForTest(t, srv, newClient) || meta.Retired ||
		len(srv.stagingStore.Entries()) != 1 || stagingIDForTest(t, srv.stagingStore, adopted) != id {
		t.Fatalf("retry did not adopt the create's staging: %+v, ok=%v", meta, ok)
	}
	writeFileAt(t, conn, &xid, adoptedFH, adopted, 0, []byte("payload"))
	closeFile(t, conn, &xid, adoptedFH, adopted)
	if data, _ := readFileData(t, conn, &xid, lookupFH(t, conn, &xid, "file"), 0, 1024); string(data) != "payload" {
		t.Fatalf("published data = %q", data)
	}
}

func TestExclusiveRetryAfterExpiryMatchesAccess(t *testing.T) {
	for _, tc := range []struct {
		name          string
		create, retry uint32
	}{
		{"read-only", nfs4.OPEN4_SHARE_ACCESS_READ, nfs4.OPEN4_SHARE_ACCESS_BOTH},
		{"writable", nfs4.OPEN4_SHARE_ACCESS_BOTH, nfs4.OPEN4_SHARE_ACCESS_READ},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, addr, cleanup := startTestServerWithServer(t, t.TempDir())
			defer cleanup()
			conn := dial(t, addr)
			defer conn.Close()
			xid := uint32(1)
			verifier := [8]byte{8}
			oldClient, id, fh := expireExclusiveCreate(t, srv, conn, &xid,
				tc.create, nfs4.EXCLUSIVE4, verifier)
			newClient := setupClient(t, conn, &xid)
			status, _, _, _ := openExclusiveFileWith(t, conn, &xid, newClient, "owner", "file",
				tc.retry, nfs4.EXCLUSIVE4, verifier)
			if status != nfs4.NFS4ERR_EXIST {
				t.Fatalf("retry with another read-only flag: %s", nfs4.Nfsstat4Name(status))
			}
			if meta, ok := srv.stagingStore.GetMeta(id); !ok || meta.ClientID != oldClient || !meta.Retired {
				t.Fatalf("rejected retry changed the create's staging: %+v, ok=%v", meta, ok)
			}
			status, adopted, adoptedFH, _ := openExclusiveFileWith(t, conn, &xid, newClient, "owner", "file",
				tc.create, nfs4.EXCLUSIVE4, verifier)
			if status != nfs4.NFS4_OK || !bytes.Equal(adoptedFH, fh) {
				t.Fatalf("retry with the same access: %s", nfs4.Nfsstat4Name(status))
			}
			if meta, ok := srv.stagingStore.GetMeta(id); !ok ||
				meta.ClientID != incarnationForTest(t, srv, newClient) || meta.Retired {
				t.Fatalf("retry did not adopt the create's staging: %+v, ok=%v", meta, ok)
			}
			closeFile(t, conn, &xid, adoptedFH, adopted)
			if len(srv.stagingStore.Entries()) != 0 {
				t.Fatal("CLOSE left staging")
			}
		})
	}
}
