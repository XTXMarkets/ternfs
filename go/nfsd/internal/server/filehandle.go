// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// Filehandles are the exports' (vfs/handle.go): an inode id, signed when
// there is a handle secret. A backend without exports has bare inode ids
// as filehandles.

// filehandleSize is the size in bytes of every filehandle.
func (s *Server) filehandleSize() int {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.HandleSize()
	}
	return len(vfs.InodeIDToFH(0))
}

// appendFilehandle appends to buf the filehandle of inode id.
func (s *Server) appendFilehandle(buf []byte, id vfs.InodeID) []byte {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.AppendHandle(buf, id)
	}
	return append(buf, vfs.InodeIDToFH(id)...)
}

// resolveFilehandle returns the inode a client's filehandle names.
func (s *Server) resolveFilehandle(fh []byte) (vfs.InodeID, uint32) {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		id, err := exports.ResolveHandle(fh)
		if err != nil {
			s.log.Debug("filehandle refused", "len", len(fh), "err", err)
			return 0, s.errToNFS(err)
		}
		return id, nfs4.NFS4_OK
	}
	id, ok := vfs.FHToInodeID(fh)
	if !ok {
		return 0, nfs4.NFS4ERR_BADHANDLE
	}
	return id, nfs4.NFS4_OK
}
