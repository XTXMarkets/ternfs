// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/XTXMarkets/ternfs/go/msgs"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/staging"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/testutil"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
	"sync"
)

type namespaceFaultVFS struct {
	vfs.TernVFS
	err    error
	apply  bool
	remote bool
}

func (fs *namespaceFaultVFS) fault(mutate func() error) error {
	if fs.apply {
		if err := mutate(); err != nil {
			return err
		}
	}
	return fs.err
}

func (fs *namespaceFaultVFS) RemoveEdge(dir vfs.InodeID, name string, edge vfs.Edge) error {
	return fs.fault(func() error { return fs.TernVFS.RemoveEdge(dir, name, edge) })
}

func (fs *namespaceFaultVFS) RenameEdge(dir vfs.InodeID, name string, edge vfs.Edge, dst vfs.InodeID, newName string) error {
	return fs.fault(func() error { return fs.TernVFS.RenameEdge(dir, name, edge, dst, newName) })
}

func (fs *namespaceFaultVFS) ClassifyMutation(op uint32, err error) vfs.MutationOutcome {
	if fs.remote {
		return (&vfs.RemoteTernVFS{}).ClassifyMutation(op, err)
	}
	return fs.TernVFS.ClassifyMutation(op, err)
}

func commitNamespaceStatus(t *testing.T, f *namespaceFixture) uint32 {
	t.Helper()
	res := sendCompound(t, f.conn, f.xid, func(w *nfs4.COMPOUND4argsWriter) {
		pw := w.AppendArgarray_Putfh()
		pw.Resume(pw.StartObject().SetData(f.fh).Finish())
		w.Resume(pw.Finish())
		w.AppendArgarray_Commit()
	})
	f.xid++
	return res.Status()
}

func namespaceOperation(t *testing.T, f *namespaceFixture, operation string) uint32 {
	t.Helper()
	switch operation {
	case "remove":
		return removeNamespaceFile(t, f, "source")
	case "rename":
		return renameNamespaceFile(t, f, "source", "target")
	case "replace":
		return renameNamespaceFile(t, f, "target", "source")
	default:
		t.Fatalf("unknown operation %q", operation)
		return nfs4.NFS4ERR_IO
	}
}

func TestNamespaceErrorOutcomes(t *testing.T) {
	for _, operation := range []string{"remove", "rename", "replace"} {
		for _, tc := range []struct {
			name     string
			err      error
			apply    bool
			remote   bool
			status   uint32
			failed   bool
			unlinked bool
		}{
			{"local rejection", os.ErrPermission, false, false, nfs4.NFS4ERR_ACCESS, false, false},
			{"lost reply", errors.New("lost reply"), true, false, nfs4.NFS4ERR_IO, true, false},
			{"send failure", errors.New("send failure"), false, false, nfs4.NFS4ERR_IO, true, false},
			{"edge gone", msgs.EDGE_NOT_FOUND, true, true, nfs4.NFS4ERR_NOENT, false, true},
			{"edge replaced", msgs.MISMATCHING_CREATION_TIME, true, true, nfs4.NFS4ERR_NOENT, false, true},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				f := newNamespaceFixture(t)
				f.server.fs = &namespaceFaultVFS{TernVFS: f.fs, err: tc.err, apply: tc.apply, remote: tc.remote}
				if operation != "remove" && tc.unlinked {
					tc.status, tc.failed, tc.unlinked = nfs4.NFS4ERR_IO, true, false
				}
				if got := namespaceOperation(t, f, operation); got != tc.status {
					t.Fatalf("%s = %s, want %s", operation, nfs4.Nfsstat4Name(got), nfs4.Nfsstat4Name(tc.status))
				}
				if tc.failed {
					assertQuarantined(t, f, f.id)
					if !f.store.Failed(f.id) {
						t.Fatal("unknown outcome lost the tombstone")
					}
					if got := commitNamespaceStatus(t, f); got != nfs4.NFS4ERR_IO {
						t.Fatalf("failed COMMIT = %s", nfs4.Nfsstat4Name(got))
					}
					if got := closeFileStatus(t, f.conn, &f.xid, f.fh, f.state); got != nfs4.NFS4ERR_EXPIRED {
						t.Fatalf("failed CLOSE = %s", nfs4.Nfsstat4Name(got))
					}
					if got := commitNamespaceStatus(t, f); got != nfs4.NFS4ERR_IO {
						t.Fatalf("COMMIT after failed CLOSE = %s", nfs4.Nfsstat4Name(got))
					}
					return
				}
				if !tc.unlinked {
					assertRejectedNamespaceWriter(t, f)
					return
				}
				meta, ok := f.store.GetMeta(f.id)
				if !ok || !meta.Unlinked || meta.Guarded {
					t.Fatalf("edge-gone writer was not detached: %+v", meta)
				}
				writeFileAt(t, f.conn, &f.xid, f.fh, f.state, 0, []byte("detached bytes"))
				closeFile(t, f.conn, &f.xid, f.fh, f.state)
				if _, err := os.Stat(filepath.Join(f.root, "source")); !os.IsNotExist(err) {
					t.Fatalf("detached writer published: %v", err)
				}
			})
		}
	}
}

func TestRenameStagedSourceAndDestination(t *testing.T) {
	for _, destinationFirst := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("destination-first=%t/restart=%t", destinationFirst, restart), func(t *testing.T) {
				f := newNamespaceFixture(t)
				state, fh := openWriteFile(t, f.conn, &f.xid, f.clientID, "target")
				destinationID := stagingIDForTest(t, f.store, state)
				writeFileAt(t, f.conn, &f.xid, f.fh, f.state, 0, []byte("source writer"))
				writeFileAt(t, f.conn, &f.xid, fh, state, 0, []byte("target writer"))
				if status := renameNamespaceFile(t, f, "source", "target"); status != nfs4.NFS4_OK {
					t.Fatalf("RENAME = %s", nfs4.Nfsstat4Name(status))
				}
				src, _ := f.store.GetMeta(f.id)
				dst, _ := f.store.GetMeta(destinationID)
				if src.Unlinked || src.Guarded || src.FileName != "target" || !dst.Unlinked || dst.Guarded {
					t.Fatalf("wrong writer dispositions: source=%+v destination=%+v", src, dst)
				}
				if restart {
					f.restart(t)
				}
				if destinationFirst {
					closeFile(t, f.conn, &f.xid, fh, state)
					closeFile(t, f.conn, &f.xid, f.fh, f.state)
				} else {
					closeFile(t, f.conn, &f.xid, f.fh, f.state)
					closeFile(t, f.conn, &f.xid, fh, state)
				}
				data, err := os.ReadFile(filepath.Join(f.root, "target"))
				if err != nil || string(data) != "source writer" {
					t.Fatalf("destination CLOSE overwrote source: %q, %v", data, err)
				}
				if _, err := os.Stat(filepath.Join(f.root, "source")); !os.IsNotExist(err) {
					t.Fatalf("source CLOSE recreated its old name: %v", err)
				}
			})
		}
	}
}

type namespaceFixture struct {
	root, disk string
	fs         *vfs.LocalTernVFS
	backend    vfs.TernVFS // serves in place of fs when set, including after restart
	store      *staging.LocalStore
	server     *Server
	conn       net.Conn
	stop       func()
	xid        uint32
	clientID   uint64
	id         vfs.InodeID
	state      [16]byte
	fh         []byte
}

type blockingNamespaceRemove struct {
	vfs.TernVFS
	entered, release chan struct{}
}

func (fs blockingNamespaceRemove) RemoveEdge(dirID vfs.InodeID, name string, edge vfs.Edge) error {
	if name == "source" {
		close(fs.entered)
		<-fs.release
	}
	return fs.TernVFS.RemoveEdge(dirID, name, edge)
}

func newNamespaceFixture(t *testing.T) *namespaceFixture {
	t.Helper()
	f := openNamespaceFixture(t)
	writeFileAt(t, f.conn, &f.xid, f.fh, f.state, 0, []byte("private data"))
	return f
}

func openNamespaceFixture(t *testing.T) *namespaceFixture {
	t.Helper()
	f := &namespaceFixture{root: t.TempDir(), disk: t.TempDir(), xid: 1}
	for name, data := range map[string]string{"source": "original", "target": "replacement"} {
		if err := os.WriteFile(filepath.Join(f.root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.fs = vfs.NewLocalTernVFS(f.root)
	f.start(t)
	t.Cleanup(func() { f.close(t) })
	f.clientID = setupClient(t, f.conn, &f.xid)
	f.state, f.fh = openWriteFile(t, f.conn, &f.xid, f.clientID, "source")
	f.id = stagingIDForTest(t, f.store, f.state)
	return f
}

func removeNamespaceFile(t *testing.T, f *namespaceFixture, name string) uint32 {
	t.Helper()
	res := sendCompound(t, f.conn, f.xid, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Putrootfh()
		rw := w.AppendArgarray_Remove()
		rw.Resume(rw.StartTarget().SetData([]byte(name)).Finish())
		w.Resume(rw.Finish())
	})
	f.xid++
	return res.Status()
}

func renameNamespaceFile(t *testing.T, f *namespaceFixture, from, to string) uint32 {
	t.Helper()
	res := sendCompound(t, f.conn, f.xid, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Putrootfh()
		w.AppendArgarray_Savefh()
		rw := w.AppendArgarray_Rename()
		rw.Resume(rw.StartOldname().SetData([]byte(from)).Finish())
		rw.Resume(rw.StartNewname().SetData([]byte(to)).Finish())
		w.Resume(rw.Finish())
	})
	f.xid++
	return res.Status()
}

func expireNamespaceClient(t *testing.T, f *namespaceFixture) {
	t.Helper()
	awaitRequestHoldsReleased(t, f.server)
	now := time.Now().Add(2 * leaseTime)
	f.server.SetClock(func() time.Time { return now })
	f.server.runLeaseSweep()
}

func assertQuarantined(t *testing.T, f *namespaceFixture, id vfs.InodeID) {
	t.Helper()
	if f.store.Get(id) != nil {
		t.Fatal("quarantined writer is still indexed")
	}
	matches, _ := filepath.Glob(filepath.Join(f.disk, staging.QuarantineDirName,
		fmt.Sprintf("%016x-*", uint64(id)), fmt.Sprintf("%016x.staging", uint64(id))))
	if len(matches) != 1 {
		t.Fatalf("quarantined staging files = %v", matches)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil || string(data) != "private data" {
		t.Fatalf("quarantined bytes = %q, %v", data, err)
	}
}

func assertRejectedNamespaceWriter(t *testing.T, f *namespaceFixture) {
	t.Helper()
	meta, _ := f.store.GetMeta(f.id)
	if meta.Guarded || meta.Unlinked || meta.FileName != "source" {
		t.Fatalf("rejection did not restore writer: %+v", meta)
	}
	data, _ := readFileData(t, f.conn, &f.xid, f.fh, 0, 128)
	if string(data) != "private data" {
		t.Fatalf("rejection lost private bytes: %q", data)
	}
	closeFile(t, f.conn, &f.xid, f.fh, f.state)
	data, err := os.ReadFile(filepath.Join(f.root, "source"))
	if err != nil || string(data) != "private data" {
		t.Fatalf("rejected operation prevented publication: %q, %v", data, err)
	}
}

func TestRemoveOpenStaging(t *testing.T) {
	f := newNamespaceFixture(t)
	if status := removeNamespaceFile(t, f, "source"); status != nfs4.NFS4_OK {
		t.Fatalf("REMOVE returned %s", nfs4.Nfsstat4Name(status))
	}
	meta, _ := f.store.GetMeta(f.id)
	if !meta.Unlinked || meta.Guarded ||
		len(f.store.FindTargets(f.fs.RootID(), "source")) != 0 {
		t.Fatalf("writer was not detached: %+v", meta)
	}
	// Recreate the pathname before closing the old descriptor.
	status, state, fh, _ := openFileForOwner(t, f.conn, &f.xid, f.clientID,
		"recreated", "source", nfs4.OPEN4_SHARE_ACCESS_BOTH, true, false)
	if status != nfs4.NFS4_OK {
		t.Fatalf("recreate returned %s", nfs4.Nfsstat4Name(status))
	}
	writeFileAt(t, f.conn, &f.xid, fh, state, 0, []byte("new pathname"))
	closeFile(t, f.conn, &f.xid, fh, state)
	writeFileAt(t, f.conn, &f.xid, f.fh, f.state, 0, []byte("old descriptor"))
	data, _ := readFileData(t, f.conn, &f.xid, f.fh, 0, 128)
	if string(data) != "old descriptor" {
		t.Fatalf("unlinked handle read = %q", data)
	}
	closeFile(t, f.conn, &f.xid, f.fh, f.state)
	data, err := os.ReadFile(filepath.Join(f.root, "source"))
	if err != nil || string(data) != "new pathname" {
		t.Fatalf("old CLOSE overwrote recreated name: %q, %v", data, err)
	}
}

func TestDetachedWriterReadsBaseSnapshot(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			f := openNamespaceFixture(t)
			var status uint32
			if replace {
				status = renameNamespaceFile(t, f, "target", "source")
			} else {
				status = removeNamespaceFile(t, f, "source")
			}
			if status != nfs4.NFS4_OK {
				t.Fatalf("detach returned %s", nfs4.Nfsstat4Name(status))
			}
			meta, _ := f.store.GetMeta(f.id)
			if !meta.Unlinked || len(meta.Dirty) != 0 {
				t.Fatalf("detach changed the staged data: %+v", meta)
			}
			for range 2 {
				data, _ := readFileData(t, f.conn, &f.xid, f.fh, 0, 128)
				if string(data) != "original" {
					t.Fatalf("detached read = %q", data)
				}
				f.restart(t)
			}
			closeFile(t, f.conn, &f.xid, f.fh, f.state)
		})
	}
}

func TestRetiredWritersFollowNamespaceChanges(t *testing.T) {
	for _, operation := range []string{"remove", "rename", "replace"} {
		t.Run(operation, func(t *testing.T) {
			f := newNamespaceFixture(t)
			expireNamespaceClient(t, f)
			meta, _ := f.store.GetMeta(f.id)
			if !meta.Retired {
				t.Fatal("fixture writer did not retire")
			}
			var status uint32
			switch operation {
			case "remove":
				status = removeNamespaceFile(t, f, "source")
			case "rename":
				status = renameNamespaceFile(t, f, "source", "target")
			case "replace":
				status = renameNamespaceFile(t, f, "target", "source")
			}
			if status != nfs4.NFS4_OK {
				t.Fatalf("%s returned %s", operation, nfs4.Nfsstat4Name(status))
			}
			if operation != "rename" {
				assertQuarantined(t, f, f.id)
				f.restart(t)
				if f.store.Get(f.id) != nil {
					t.Fatal("quarantined retired writer returned on restart")
				}
				return
			}
			meta, _ = f.store.GetMeta(f.id)
			if meta.FileName != "target" || meta.Guarded {
				t.Fatalf("retired writer stayed at the old name: %+v", meta)
			}
			clientID := setupClient(t, f.conn, &f.xid)
			status, state, fh, _ := openFileForOwner(t, f.conn, &f.xid, clientID,
				"test-owner-source", "target", nfs4.OPEN4_SHARE_ACCESS_BOTH, false, false)
			if status != nfs4.NFS4_OK {
				t.Fatalf("reclaim returned %s", nfs4.Nfsstat4Name(status))
			}
			closeFile(t, f.conn, &f.xid, fh, state)
			if _, err := os.Stat(filepath.Join(f.root, "source")); !os.IsNotExist(err) {
				t.Fatalf("reclaim resurrected old source: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(f.root, "target"))
			if err != nil || string(data) != "private data" {
				t.Fatalf("reclaimed data = %q, %v", data, err)
			}
		})
	}
}

func TestExpiredDetachedWritersAreCollected(t *testing.T) {
	for _, retiredBeforeRestart := range []bool{false, true} {
		t.Run(fmt.Sprintf("already-retired=%t", retiredBeforeRestart), func(t *testing.T) {
			f := newNamespaceFixture(t)
			if status := removeNamespaceFile(t, f, "source"); status != nfs4.NFS4_OK {
				t.Fatal(nfs4.Nfsstat4Name(status))
			}
			if retiredBeforeRestart {
				meta, _ := f.store.GetMeta(f.id)
				if err := f.store.Get(f.id).Retire(meta.ClientID, meta.NFSStateID); err != nil {
					t.Fatal(err)
				}
				f.restart(t)
			}
			expireNamespaceClient(t, f)
			for _, suffix := range []string{".staging", ".meta"} {
				_, err := os.Stat(filepath.Join(f.disk, fmt.Sprintf("%016x%s", uint64(f.id), suffix)))
				if !os.IsNotExist(err) {
					t.Fatalf("expired detached %s survived: %v", suffix, err)
				}
			}
			// A writer which was retired before it was detached was headed for
			// quarantine; a crash before that must not turn into deletion.
			if retiredBeforeRestart {
				assertQuarantined(t, f, f.id)
			}
			f.restart(t)
			if f.store.Get(f.id) != nil {
				t.Fatal("collected writer returned")
			}
		})
	}
}

func TestDetachedCloseDoesNotLockOldName(t *testing.T) {
	f := newNamespaceFixture(t)
	if status := removeNamespaceFile(t, f, "source"); status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	unlock := f.server.lockMutationTargets(mutationTarget{dirID: f.fs.RootID(), name: "source"})
	defer unlock()
	f.conn.SetDeadline(time.Now().Add(time.Second))
	closeFile(t, f.conn, &f.xid, f.fh, f.state)
}

func (f *namespaceFixture) start(t *testing.T) {
	t.Helper()
	var err error
	f.store, err = staging.NewLocalStore(f.disk, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend := vfs.TernVFS(f.fs)
	if f.backend != nil {
		backend = f.backend
	}
	f.server, err = NewServer(backend, f.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, stop := serveTestServer(t, f.server)
	f.stop = stop
	f.conn = dial(t, addr)
}

func (f *namespaceFixture) close(t *testing.T) {
	t.Helper()
	f.conn.Close()
	f.stop()
	staging.CloseFiles(t, f.store)
}

func (f *namespaceFixture) restart(t *testing.T) {
	t.Helper()
	f.close(t)
	f.start(t)
}

func renameNamespaceIntoDirectory(t *testing.T, f *namespaceFixture) uint32 {
	t.Helper()
	dirFH := lookupFH(t, f.conn, &f.xid, "other")
	res := sendCompound(t, f.conn, f.xid, func(w *nfs4.COMPOUND4argsWriter) {
		w.AppendArgarray_Putrootfh()
		w.AppendArgarray_Savefh()
		pw := w.AppendArgarray_Putfh()
		pw.Resume(pw.StartObject().SetData(dirFH).Finish())
		w.Resume(pw.Finish())
		rw := w.AppendArgarray_Rename()
		rw.Resume(rw.StartOldname().SetData([]byte("source")).Finish())
		rw.Resume(rw.StartNewname().SetData([]byte("moved")).Finish())
		w.Resume(rw.Finish())
	})
	f.xid++
	return res.Status()
}

func TestRetiredSourceDoesNotBlockRename(t *testing.T) {
	for _, destination := range []string{"absent", "retired", "active", "rejected", "checkpoint failure"} {
		t.Run(destination, func(t *testing.T) {
			f := newNamespaceFixture(t)
			expiredIncarnation := incarnationForTest(t, f.server, f.clientID)
			expireNamespaceClient(t, f)
			dir, err := f.fs.Mkdir(f.fs.RootID(), "other")
			if err != nil {
				t.Fatal(err)
			}
			var destinationID vfs.InodeID
			if destination == "rejected" {
				if _, err := f.fs.Mkdir(dir, "moved"); err != nil {
					t.Fatal(err)
				}
			} else if destination != "absent" {
				base, err := createFile(f.fs, dir, "moved", "displaced")
				if err != nil {
					t.Fatal(err)
				}
				var cookie vfs.Cookie
				destinationID, cookie, err = f.fs.ConstructFile(dir)
				if err != nil {
					t.Fatal(err)
				}
				clientID := expiredIncarnation
				if destination == "active" {
					clientID = incarnationForTest(t, f.server, setupClient(t, f.conn, &f.xid))
				}
				stateID := f.server.opens.NewStateID()
				sf, err := f.store.Create(destinationID, staging.Meta{
					DirID: dir, FileName: "moved", BaseID: base, BaseSize: 9,
					ClientID: clientID, NFSStateID: stateID, TernCookie: cookie,
				})
				if err != nil {
					t.Fatal(err)
				}
				if destination != "active" {
					if err := sf.Retire(clientID, stateID); err != nil {
						t.Fatal(err)
					}
				}
			}
			var savedMetaPath string
			if destination == "checkpoint failure" {
				sf := f.store.Get(destinationID).(*staging.LocalFile)
				savedMetaPath = sf.MetaPath()
				sf.SetMetaPath(filepath.Join(f.disk, "missing", "destination.meta"))
			}
			status := renameNamespaceIntoDirectory(t, f)
			if savedMetaPath != "" {
				f.store.Get(destinationID).(*staging.LocalFile).SetMetaPath(savedMetaPath)
			}
			if destination == "rejected" || destination == "checkpoint failure" {
				if status == nfs4.NFS4_OK || status == nfs4.NFS4ERR_FILE_OPEN {
					t.Fatalf("failed rename returned %s", nfs4.Nfsstat4Name(status))
				}
				for _, id := range []vfs.InodeID{f.id, destinationID} {
					if id == 0 {
						continue
					}
					meta, ok := f.store.GetMeta(id)
					if !ok || meta.Guarded || meta.Unlinked || !meta.Retired {
						t.Fatalf("failed rename changed retired writer: %+v, %t", meta, ok)
					}
				}
				if _, err := os.Stat(filepath.Join(f.root, "source")); err != nil {
					t.Fatalf("failed rename lost source: %v", err)
				}
				return
			}
			if status != nfs4.NFS4_OK {
				t.Fatalf("retired-only source blocked rename: %s", nfs4.Nfsstat4Name(status))
			}
			assertQuarantined(t, f, f.id)
			if destinationID != 0 {
				meta, ok := f.store.GetMeta(destinationID)
				if destination == "active" {
					if !ok || !meta.Unlinked || meta.Guarded {
						t.Fatalf("active destination was not detached: %+v, %t", meta, ok)
					}
				} else if ok {
					t.Fatal("retired destination staging was retained")
				}
			}
			data, err := os.ReadFile(filepath.Join(f.root, "other", "moved"))
			if err != nil || string(data) != "original" {
				t.Fatalf("moved file = %q, %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(f.root, "source")); !os.IsNotExist(err) {
				t.Fatalf("source reappeared: %v", err)
			}
			f.restart(t)
			if f.store.Get(f.id) != nil {
				t.Fatal("quarantined source writer returned on restart")
			}
		})
	}
}

func TestActiveSourceStillBlocksCrossDirectoryRename(t *testing.T) {
	f := newNamespaceFixture(t)
	expireNamespaceClient(t, f)
	if _, err := f.fs.Mkdir(f.fs.RootID(), "other"); err != nil {
		t.Fatal(err)
	}
	clientID := setupClient(t, f.conn, &f.xid)
	status, state, fh, _ := openFileForOwner(t, f.conn, &f.xid, clientID,
		"live-source", "source", nfs4.OPEN4_SHARE_ACCESS_BOTH, false, false)
	if status != nfs4.NFS4_OK {
		t.Fatal(nfs4.Nfsstat4Name(status))
	}
	if status := renameNamespaceIntoDirectory(t, f); status != nfs4.NFS4ERR_FILE_OPEN {
		t.Fatalf("live source returned %s, want FILE_OPEN", nfs4.Nfsstat4Name(status))
	}
	meta, _ := f.store.GetMeta(f.id)
	if !meta.Retired || meta.Guarded || meta.Unlinked {
		t.Fatalf("rejected move changed retired sibling: %+v", meta)
	}
	closeFile(t, f.conn, &f.xid, fh, state)
	if status := renameNamespaceIntoDirectory(t, f); status != nfs4.NFS4_OK {
		t.Fatalf("closed source still blocked rename: %s", nfs4.Nfsstat4Name(status))
	}
}

func TestRenameOpenStaging(t *testing.T) {
	f := newNamespaceFixture(t)
	// A writer based on a different published version must also follow the
	// pathname. This occurs when one writer publishes while another is open:
	// another file is linked over the name, as a publication does. The
	// first writer's base stays readable through its handle. CreateFile,
	// the bookkeeping API, would free the old inode instead, and the local
	// backend could give its number to a new internal file, which PUTFH of
	// the old handle then rejects.
	other, cookie, err := f.fs.ConstructFile(f.fs.RootID())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.fs.LinkFile(other, cookie, f.fs.RootID(), "source", nil); err != nil {
		t.Fatal(err)
	}
	baseID, ok := vfs.FHToInodeID(f.fh)
	if !ok {
		t.Fatal("first writer's handle does not decode")
	}
	if data, err := readAll(f.fs, baseID); err != nil || string(data) != "original" {
		t.Fatalf("first writer's base after the publication: %q %v", data, err)
	}
	status, state, fh, _ := openFileForOwner(t, f.conn, &f.xid, f.clientID,
		"second-owner", "source", nfs4.OPEN4_SHARE_ACCESS_BOTH, false, false)
	if status != nfs4.NFS4_OK {
		t.Fatalf("second OPEN returned %s", nfs4.Nfsstat4Name(status))
	}
	second := stagingIDForTest(t, f.store, state)
	meta, _ := f.store.GetMeta(second)
	if meta.BaseID != other {
		t.Fatal("fixture did not open a different base inode")
	}
	if status := renameNamespaceFile(t, f, "source", "target"); status != nfs4.NFS4_OK {
		t.Fatalf("RENAME returned %s", nfs4.Nfsstat4Name(status))
	}
	for _, id := range []vfs.InodeID{f.id, second} {
		meta, _ := f.store.GetMeta(id)
		if meta.Guarded || meta.FileName != "target" {
			t.Fatalf("writer did not follow rename: %+v", meta)
		}
	}
	writeFileAt(t, f.conn, &f.xid, f.fh, f.state, 0, []byte("first version"))
	writeFileAt(t, f.conn, &f.xid, fh, state, 0, []byte("last version"))
	f.restart(t)
	closeFile(t, f.conn, &f.xid, f.fh, f.state)
	closeFile(t, f.conn, &f.xid, fh, state)
	data, err := os.ReadFile(filepath.Join(f.root, "target"))
	if err != nil || string(data) != "last version" {
		t.Fatalf("last writer did not publish at new name: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "source")); !os.IsNotExist(err) {
		t.Fatalf("old name reappeared: %v", err)
	}
}

func TestCloseWaitsForStagedRename(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "existing.txt"), []byte("original"), 0644,
	); err != nil {
		t.Fatal(err)
	}
	baseFS := vfs.NewLocalTernVFS(dir)
	fs := &blockingRenameVFS{
		TernVFS: baseFS,
		dstName: "renamed.txt",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	staging, err := staging.NewLocalStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(fs, staging, nil)
	if err != nil {
		t.Fatal(err)
	}
	addr, cleanup := serveTestServer(t, srv)
	defer cleanup()
	conn := dial(t, addr)
	defer conn.Close()

	xid := uint32(1)
	clientID := setupClient(t, conn, &xid)
	stateID, fh := openWriteFile(
		t, conn, &xid, clientID, "existing.txt",
	)
	writeFileAt(t, conn, &xid, fh, stateID, 0, []byte("updated!"))

	renameDone := make(chan uint32, 1)
	go func() {
		renameConn := dial(t, addr)
		defer renameConn.Close()
		res := sendCompound(t, renameConn, 100, func(w *nfs4.COMPOUND4argsWriter) {
			w.AppendArgarray_Putrootfh()
			w.AppendArgarray_Savefh()
			rw := w.AppendArgarray_Rename()
			buf := rw.StartOldname().SetData([]byte("existing.txt")).Finish()
			rw.Resume(buf)
			buf = rw.StartNewname().SetData([]byte("renamed.txt")).Finish()
			rw.Resume(buf)
			w.Resume(rw.Finish())
		})
		renameDone <- res.Status()
	}()
	<-fs.entered

	closeDone := make(chan uint32, 1)
	go func() {
		closeConn := dial(t, addr)
		defer closeConn.Close()
		closeXID := uint32(200)
		closeDone <- closeFileStatus(
			t, closeConn, &closeXID, fh, stateID)
	}()
	select {
	case status := <-closeDone:
		close(fs.release)
		t.Fatalf("CLOSE completed during RENAME with status %s",
			nfs4.Nfsstat4Name(status))
	case <-time.After(100 * time.Millisecond):
	}
	close(fs.release)

	if status := <-renameDone; status != nfs4.NFS4_OK {
		t.Fatalf("RENAME status = %s, want NFS4_OK",
			nfs4.Nfsstat4Name(status))
	}
	if status := <-closeDone; status != nfs4.NFS4_OK {
		t.Fatalf("CLOSE status = %s, want NFS4_OK",
			nfs4.Nfsstat4Name(status))
	}
	if _, err := os.Stat(filepath.Join(dir, "existing.txt")); !os.IsNotExist(err) {
		t.Fatalf("old name exists after CLOSE: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "renamed.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "updated!" {
		t.Fatalf("renamed file content = %q, want %q", data, "updated!")
	}
}

// blockingRenameVFS holds the first rename to dstName until release.
type blockingRenameVFS struct {
	vfs.TernVFS
	dstName          string
	entered, release chan struct{}
	once             sync.Once
}

func (fs *blockingRenameVFS) RenameEdge(srcDirID vfs.InodeID, srcName string, edge vfs.Edge, dstDirID vfs.InodeID, dstName string) error {
	if dstName == fs.dstName {
		fs.once.Do(func() { close(fs.entered) })
		<-fs.release
	}
	return fs.TernVFS.RenameEdge(srcDirID, srcName, edge, dstDirID, dstName)
}

// With signed filehandles a RENAME between two exports is refused with
// NFS4ERR_XDEV, and one inside an export is not. Unsigned handles name no
// export, so then a RENAME may cross.
func TestRenameBetweenExports(t *testing.T) {
	for _, secret := range [][]byte{bytes.Repeat([]byte{1}, vfs.MinHandleSecretSize), nil} {
		root := t.TempDir()
		for _, dir := range []string{"a", "b"} {
			if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "a", "f"), []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		fs, err := vfs.NewExportedTernVFS(vfs.NewLocalTernVFS(root), []string{"/a", "/b"}, nil, secret)
		if err != nil {
			t.Fatal(err)
		}
		_, addr, cleanup := startTestServerWithVFS(t, fs)
		conn := dial(t, addr)
		xid := uint32(1)
		aFH, bFH := lookupFH(t, conn, &xid, "a"), lookupFH(t, conn, &xid, "b")
		rename := func(from, to []byte, oldName, newName string) uint32 {
			res := sendCompound(t, conn, xid, func(w *nfs4.COMPOUND4argsWriter) {
				putfhOp(w, from)
				w.AppendArgarray_Savefh()
				putfhOp(w, to)
				rw := w.AppendArgarray_Rename()
				rw.Resume(rw.StartOldname().SetData([]byte(oldName)).Finish())
				rw.Resume(rw.StartNewname().SetData([]byte(newName)).Finish())
				w.Resume(rw.Finish())
			})
			xid++
			return res.Status()
		}
		if status := rename(aFH, aFH, "f", "g"); status != nfs4.NFS4_OK {
			t.Errorf("signed %v: RENAME inside an export: %s", secret != nil, nfs4.Nfsstat4Name(status))
		}
		want := uint32(nfs4.NFS4ERR_XDEV)
		if secret == nil {
			want = nfs4.NFS4_OK
		}
		if status := rename(aFH, bFH, "g", "g"); status != want {
			t.Errorf("signed %v: RENAME between exports: %s, want %s", secret != nil, nfs4.Nfsstat4Name(status), nfs4.Nfsstat4Name(want))
		}
		conn.Close()
		cleanup()
	}
}

// getattrSize returns the status of a GETATTR of fh's size, and the size.
func getattrSize(t *testing.T, conn net.Conn, xid *uint32, fh []byte) (uint32, uint64) {
	t.Helper()
	res := sendCompound(t, conn, *xid, func(w *nfs4.COMPOUND4argsWriter) {
		putfhOp(w, fh)
		gw := w.AppendArgarray_Getattr()
		bw := gw.StartAttrRequest()
		bw.AppendData(1 << nfs4.FATTR4_SIZE)
		gw.Resume(bw.Finish())
		w.Resume(gw.Finish())
	})
	*xid++
	if res.Status() != nfs4.NFS4_OK {
		return res.Status(), 0
	}
	iter := expectOK(t, res)
	nextOp(t, &iter)
	data := getAttrData(t, nextOp(t, &iter).Value().AsGETATTR4resEntry().Value().AsGETATTR4resok())
	return nfs4.NFS4_OK, binary.BigEndian.Uint64(data)
}

// A LOOKUP by the writer's client during its CLOSE's upload returns the
// staging inode the CLOSE is linking, without waiting for the upload. That
// handle's attributes and data are the closed file's, during the upload and
// after it, when LOOKUP returns the same handle.
func TestLookupDuringUploadReturnsStagingInode(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	looked := make(chan []byte, 1)
	go func() { looked <- lookupFH(t, conn, xid, "doc") }()
	handle := testutil.AwaitValue(t, looked, "LOOKUP during the upload")
	if !bytes.Equal(handle, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("LOOKUP during the upload returned %x, want the staging inode %v", handle, stagingID)
	}
	if status, size := getattrSize(t, conn, xid, handle); status != nfs4.NFS4_OK || size != 5 {
		t.Fatalf("GETATTR during the upload %s size %d, want the closed size 5", nfs4.Nfsstat4Name(status), size)
	}
	if status, data := readStateid(t, conn, xid, handle, [16]byte{}); status != nfs4.NFS4_OK || data != "saved" {
		t.Fatalf("READ during the upload %s %q, want the closed data", nfs4.Nfsstat4Name(status), data)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("CLOSE %s", nfs4.Nfsstat4Name(got))
	}
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, handle) {
		t.Fatalf("LOOKUP after the upload returned %x, want %x", got, handle)
	}
	if status, size := getattrSize(t, conn, xid, handle); status != nfs4.NFS4_OK || size != 5 {
		t.Fatalf("GETATTR after the upload %s size %d", nfs4.Nfsstat4Name(status), size)
	}
}

// Another client's LOOKUP during the upload returns the inode the name
// holds. A guard: a version is visible to other clients once it is linked.
func TestLookupDuringOtherClientsUploadReturnsLinkedInode(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid, _ := f.otherClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, fh) {
		t.Fatalf("other client's LOOKUP during the upload returned %x, want %x", got, fh)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("CLOSE %s", nfs4.Nfsstat4Name(got))
	}
}

// A first attempt that fails leaves the name to the inode it held. The
// staging inode's handle taken during the upload is then STALE, and a later
// save of the name publishes and resolves as any other.
func TestLookupAfterFailedUpload(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, rejectLink)
	handle := lookupFH(t, conn, xid, "doc")
	if !bytes.Equal(handle, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("LOOKUP during the upload returned %x, want the staging inode %v", handle, stagingID)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4ERR_IO {
		t.Fatalf("CLOSE %s, want IO", nfs4.Nfsstat4Name(got))
	}
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, fh) {
		t.Fatalf("LOOKUP after the failure returned %x, want the old inode %x", got, fh)
	}
	if status, _ := getattrSize(t, conn, xid, handle); status != nfs4.NFS4ERR_STALE {
		t.Fatalf("GETATTR of the unlinked staging inode %s, want STALE", nfs4.Nfsstat4Name(status))
	}
	sid, fh, stagingID = f.writer(t, "doc", "second")
	mustCloseStatus(t, f, fh, sid, nfs4.NFS4_OK, "later save")
	if published := mustPublished(t, f.fs.TernVFS, "doc", "second"); published != stagingID {
		t.Fatalf("later save published %v, want its staging inode %v", published, stagingID)
	}
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("LOOKUP after the later save returned %x", got)
	}
}

// A first attempt that the backend does not answer resolves the name to
// the staging inode while it runs and to the old inode once it has
// delayed. The retried CLOSE publishes through a fresh transient, which
// LOOKUP then returns.
func TestLookupDuringDelayedUpload(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, stagingID := f.writer(t, "doc", "saved")
	conn, xid := f.sameClient(t)
	release, closed := f.holdUpload(t, fh, sid, stagingID, func(func() error) error { return msgs.TIMEOUT })
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("LOOKUP during the upload returned %x, want the staging inode %v", got, stagingID)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4ERR_DELAY {
		t.Fatalf("CLOSE %s, want DELAY", nfs4.Nfsstat4Name(got))
	}
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, fh) {
		t.Fatalf("LOOKUP after the delay returned %x, want the old inode %x", got, fh)
	}
	mustCloseStatus(t, f, fh, sid, nfs4.NFS4_OK, "retry")
	published := mustPublished(t, f.fs.TernVFS, "doc", "saved")
	if published == stagingID {
		t.Fatal("the retry published the scrapped staging inode")
	}
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, vfs.InodeIDToFH(published)) {
		t.Fatalf("LOOKUP after the retry returned %x, want the published %v", got, published)
	}
}

// A replacement whose base cannot be read fails before its link: the name
// resolves to the old inode afterwards. The retried CLOSE is a first
// attempt again, and a LOOKUP during its upload returns its staging inode.
func TestLookupAfterHydrationFailure(t *testing.T) {
	f := newPublishFixture(t)
	sid, fh, _ := f.writer(t, "doc", "0123456789")
	closeFile(t, f.conn, f.xid, fh, sid)
	sid, fh = openWriteFile(t, f.conn, f.xid, f.clientID, "doc")
	stagingID := stagingIDForTest(t, f.store, sid)
	f.fs.set(func() { f.fs.readTimeouts = 1 << 20 })
	writeFileAt(t, f.conn, f.xid, fh, sid, 0, []byte("AB"))
	mustCloseStatus(t, f, fh, sid, nfs4.NFS4ERR_DELAY, "unanswered hydration")
	f.fs.set(func() { f.fs.readTimeouts = 0 })
	conn, xid := f.sameClient(t)
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, fh) {
		t.Fatalf("LOOKUP after the hydration failure returned %x, want the old inode %x", got, fh)
	}
	release, closed := f.holdUpload(t, fh, sid, stagingID, applyLink)
	if got := lookupFH(t, conn, xid, "doc"); !bytes.Equal(got, vfs.InodeIDToFH(stagingID)) {
		t.Fatalf("LOOKUP during the retried upload returned %x, want the staging inode %v", got, stagingID)
	}
	release()
	if got := testutil.AwaitValue(t, closed, "the CLOSE"); got != nfs4.NFS4_OK {
		t.Fatalf("retried CLOSE %s", nfs4.Nfsstat4Name(got))
	}
	mustPublished(t, f.fs.TernVFS, "doc", "AB23456789")
}
