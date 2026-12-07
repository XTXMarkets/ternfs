// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// Filehandles are the exports' (vfs/handle.go): an inode id, signed with
// its export when the exports have handle secrets. A backend without
// exports has bare inode ids as filehandles.

// exportVia returns the export of id, reached through an inode of export
// via (vfs.ExportedTernVFS.ExportVia).
func (s *Server) exportVia(via vfs.InodeID, id vfs.InodeID) vfs.InodeID {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.ExportVia(via, id)
	}
	return 0
}

// filehandleSize is the size in bytes of every filehandle.
func (s *Server) filehandleSize() int {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.HandleSize()
	}
	return len(vfs.InodeIDToFH(0))
}

// appendFilehandle appends to buf the filehandle of inode id of export.
func (s *Server) appendFilehandle(buf []byte, id vfs.InodeID, export vfs.InodeID) []byte {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.AppendHandle(buf, id, export)
	}
	return append(buf, vfs.InodeIDToFH(id)...)
}

// resolveFilehandle returns the inode a client's filehandle names and its
// export.
func (s *Server) resolveFilehandle(fh []byte) (id vfs.InodeID, export vfs.InodeID, status uint32) {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		id, export, err := exports.ResolveHandle(fh)
		if err != nil {
			s.log.Debug("filehandle refused", "len", len(fh), "err", err)
			return 0, 0, s.errToNFS(err)
		}
		return id, export, nfs4.NFS4_OK
	}
	id, ok := vfs.FHToInodeID(fh)
	if !ok {
		return 0, 0, nfs4.NFS4ERR_BADHANDLE
	}
	return id, 0, nfs4.NFS4_OK
}
