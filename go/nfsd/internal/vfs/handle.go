// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package vfs

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
)

// Filehandles signed with the handle secret.
//
// An inode id is easy to guess, so a bare inode id as a filehandle lets a
// client name any inode, exported or not. With a handle secret a
// filehandle is signed:
//
//	[0:8]   inode id
//	[8:16]  inode id of the root directory of the export the client
//	        reached the inode through, or 0 for a directory above the
//	        exports
//	[16:32] HMAC-SHA256 of the first 16 bytes under the handle secret,
//	        truncated
//
// The MAC shows that this server, or another with the secret, gave the
// handle out, which it does only for an inode a client reached through the
// export it names. Since the export is signed too, a client cannot move a
// handle into another export. A handle stays valid when its inode is later
// moved out of the export.

const (
	// MinHandleSecretSize is the least size of a handle secret, in bytes.
	MinHandleSecretSize = 16

	bareHandleSize   = 8
	handleMACSize    = 16
	signedHandleSize = 8 + 8 + handleMACSize
)

var (
	errBadHandle   = nfs4.Error(nfs4.NFS4ERR_BADHANDLE)
	errStaleHandle = nfs4.Error(nfs4.NFS4ERR_STALE)
)

// SignsHandles reports whether filehandles are signed.
func (x *ExportedTernVFS) SignsHandles() bool {
	return x.secret != nil
}

// HandleSize is the size in bytes of every filehandle.
func (x *ExportedTernVFS) HandleSize() int {
	if x.SignsHandles() {
		return signedHandleSize
	}
	return bareHandleSize
}

// ExportVia returns the export of id, as the id of the export's root
// directory, or 0 for a directory above the exports. The caller reached id
// through an inode of export via: by a lookup in it, as its parent, or
// because it is the same inode. Unsigned filehandles do not name their
// export, so without a handle secret the export of every inode is 0.
func (x *ExportedTernVFS) ExportVia(via InodeID, id InodeID) InodeID {
	if !x.SignsHandles() || x.AboveExport(id) {
		return 0
	}
	if _, ok := x.roots[id]; ok {
		return id
	}
	return via
}

// AppendHandle appends to buf the filehandle of id, an inode of export:
// what ExportVia returned for it.
func (x *ExportedTernVFS) AppendHandle(buf []byte, id InodeID, export InodeID) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(id))
	if !x.SignsHandles() {
		return buf
	}
	buf = binary.BigEndian.AppendUint64(buf, uint64(export))
	mac := x.handleMAC(buf[len(buf)-16:])
	return append(buf, mac[:]...)
}

// ResolveHandle returns the inode a filehandle names and its export. A
// handle of the wrong size is NFS4ERR_BADHANDLE. One this server would not
// have given out is NFS4ERR_STALE, as is a handle from before the exports
// or the secret changed: a client then looks the file up again.
func (x *ExportedTernVFS) ResolveHandle(fh []byte) (id InodeID, export InodeID, err error) {
	if len(fh) != x.HandleSize() {
		// The other size is a handle from before the handle secret was
		// set or removed.
		if len(fh) == bareHandleSize || len(fh) == signedHandleSize {
			return 0, 0, errStaleHandle
		}
		return 0, 0, errBadHandle
	}
	id = InodeID(binary.BigEndian.Uint64(fh))
	if !x.SignsHandles() {
		return id, 0, nil
	}
	want := x.handleMAC(fh[:16])
	if !hmac.Equal(fh[16:], want[:]) {
		return 0, 0, errStaleHandle
	}
	// A valid MAC from before the exports changed may name an export that
	// is gone, or a directory that is no longer above one.
	export = InodeID(binary.BigEndian.Uint64(fh[8:]))
	if export == 0 {
		if !x.AboveExport(id) {
			return 0, 0, errStaleHandle
		}
	} else if _, ok := x.roots[export]; !ok {
		return 0, 0, errStaleHandle
	}
	return id, x.ExportVia(export, id), nil
}

func (x *ExportedTernVFS) handleMAC(signed []byte) [handleMACSize]byte {
	h := hmac.New(sha256.New, x.secret)
	h.Write(signed)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return [handleMACSize]byte(sum[:])
}
