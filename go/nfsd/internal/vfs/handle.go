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
//	[8:24]  HMAC-SHA256 of the inode id under the handle secret, truncated
//
// The MAC shows that this server, or another with the secret, gave the
// handle out, which it does only for an inode a client reached through an
// export. The handle does not say which export, so it stays the same when
// the exports change. It also stays valid when its inode is later moved
// out of the exports, when its export is removed, or when a directory
// above it is excluded.

const (
	// MinHandleSecretSize is the least size of a handle secret, in bytes.
	MinHandleSecretSize = 16

	bareHandleSize   = 8
	handleMACSize    = 16
	signedHandleSize = bareHandleSize + handleMACSize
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

// AppendHandle appends to buf the filehandle of id.
func (x *ExportedTernVFS) AppendHandle(buf []byte, id InodeID) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(id))
	if !x.SignsHandles() {
		return buf
	}
	mac := x.handleMAC(buf[len(buf)-bareHandleSize:])
	return append(buf, mac[:]...)
}

// ResolveHandle returns the inode a filehandle names. A handle this server
// could not have given out is NFS4ERR_BADHANDLE: the wrong size, or a MAC
// that does not verify. That is a forged or corrupt handle, or one from
// before the handle secret changed. The handle of a directory that is now
// excluded is NFS4ERR_STALE, signed or not.
func (x *ExportedTernVFS) ResolveHandle(fh []byte) (InodeID, error) {
	if len(fh) != x.HandleSize() {
		return 0, errBadHandle
	}
	id := InodeID(binary.BigEndian.Uint64(fh))
	if x.SignsHandles() {
		want := x.handleMAC(fh[:bareHandleSize])
		if !hmac.Equal(fh[bareHandleSize:], want[:]) {
			return 0, errBadHandle
		}
	}
	if x.Excluded(id) {
		return 0, errStaleHandle
	}
	return id, nil
}

func (x *ExportedTernVFS) handleMAC(signed []byte) [handleMACSize]byte {
	h := hmac.New(sha256.New, x.secret)
	h.Write(signed)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return [handleMACSize]byte(sum[:])
}
