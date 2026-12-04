// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// exportVia returns the export of id, reached through an inode of export
// via (vfs.ExportedTernVFS.ExportVia).
func (s *Server) exportVia(via vfs.InodeID, id vfs.InodeID) vfs.InodeID {
	if exports, ok := s.fs.(*vfs.ExportedTernVFS); ok {
		return exports.ExportVia(via, id)
	}
	return 0
}
