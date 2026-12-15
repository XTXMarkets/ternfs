// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package vfs

import (
	"bytes"
	"testing"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
)

var testHandleSecret = bytes.Repeat([]byte{0xa1}, MinHandleSecretSize)

func signedExports(t *testing.T, inner TernVFS, exports []string, secret []byte) *ExportedTernVFS {
	t.Helper()
	fs, err := NewExportedTernVFS(inner, exports, nil, secret)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func wantHandleError(t *testing.T, fs *ExportedTernVFS, what string, fh []byte, status uint32) {
	t.Helper()
	if id, export, err := fs.ResolveHandle(fh); err != nfs4.Error(status) {
		t.Errorf("%s: resolved to inode %v of export %v, %v; want %s", what, id, export, err, nfs4.Nfsstat4Name(status))
	}
}

// With a handle secret a client reaches an inode only with a handle the
// server gave out: one signed for the export the client walked into.
func TestSignedHandles(t *testing.T) {
	inner := exportTree(t)
	exports := []string{"/projects/alpha", "/projects/other"}
	fs := signedExports(t, inner, exports, testHandleSecret)
	alpha := lookupPath(t, fs, "/projects/alpha")
	other := lookupPath(t, fs, "/projects/other")
	file := lookupPath(t, fs, "/projects/alpha/file")
	top := lookupPath(t, inner, "/top")

	fileFH := fs.AppendHandle(nil, file, alpha)
	if len(fileFH) != fs.HandleSize() {
		t.Errorf("handle of %d bytes, want %d", len(fileFH), fs.HandleSize())
	}
	// The server that gave the handle out accepts it, and so does one with
	// the same secret, as after a restart or on another server of a pool.
	for _, server := range []*ExportedTernVFS{fs, signedExports(t, inner, exports, testHandleSecret)} {
		if id, export, err := server.ResolveHandle(fileFH); err != nil || id != file || export != alpha {
			t.Errorf("resolved to inode %v of export %v, %v", id, export, err)
		}
	}

	wantHandleError(t, fs, "a bare inode id", InodeIDToFH(file), nfs4.NFS4ERR_BADHANDLE)
	wantHandleError(t, fs, "a handle of no known size", fileFH[:20], nfs4.NFS4ERR_BADHANDLE)
	// A client holding handles of one export cannot make one for an inode
	// it guessed, or move one into another export.
	forged := bytes.Clone(fileFH)
	copy(forged, InodeIDToFH(top))
	wantHandleError(t, fs, "a handle with another inode id", forged, nfs4.NFS4ERR_BADHANDLE)
	forged = bytes.Clone(fileFH)
	copy(forged[8:], InodeIDToFH(other))
	wantHandleError(t, fs, "a handle with another export", forged, nfs4.NFS4ERR_BADHANDLE)
	forged = bytes.Clone(fileFH)
	forged[len(forged)-1] ^= 1
	wantHandleError(t, fs, "a handle with another MAC", forged, nfs4.NFS4ERR_BADHANDLE)
	// A correctly signed handle names only a current export, or a directory
	// above the exports; others have been revoked.
	wantHandleError(t, fs, "a signed handle of a hidden directory", fs.AppendHandle(nil, top, 0), nfs4.NFS4ERR_STALE)
	wantHandleError(t, fs, "a handle signed for no export", fs.AppendHandle(nil, file, 0), nfs4.NFS4ERR_STALE)

	// After a restart with other exports, a handle of an export that is
	// gone is stale; one of an export that stayed is not.
	fewer := signedExports(t, inner, []string{"/projects/other"}, testHandleSecret)
	wantHandleError(t, fewer, "a handle of a removed export", fileFH, nfs4.NFS4ERR_STALE)
	otherFH := fs.AppendHandle(nil, other, other)
	if id, export, err := fewer.ResolveHandle(otherFH); err != nil || id != other || export != other {
		t.Errorf("handle of an export that stayed: resolved to inode %v of export %v, %v", id, export, err)
	}
	// A handle signed with a secret that has since changed is stale.
	changed := signedExports(t, inner, exports, bytes.Repeat([]byte{0x07}, 32))
	wantHandleError(t, changed, "a handle signed with a changed secret", fileFH, nfs4.NFS4ERR_BADHANDLE)
}

// Without a handle secret a filehandle is the bare inode id.
func TestUnsignedHandles(t *testing.T) {
	inner := exportTree(t)
	fs := signedExports(t, inner, []string{"/projects/alpha"}, nil)
	alpha := lookupPath(t, fs, "/projects/alpha")
	file := lookupPath(t, fs, "/projects/alpha/file")
	if export := fs.ExportVia(alpha, file); export != 0 {
		t.Errorf("export of a file: %v, want 0", export)
	}
	fh := fs.AppendHandle(nil, file, 0)
	if !bytes.Equal(fh, InodeIDToFH(file)) {
		t.Errorf("handle %x, want the inode id", fh)
	}
	if id, export, err := fs.ResolveHandle(fh); err != nil || id != file || export != 0 {
		t.Errorf("resolved to inode %v of export %v, %v", id, export, err)
	}
	// A handle from when there was a secret.
	signed := signedExports(t, inner, []string{"/projects/alpha"}, testHandleSecret)
	wantHandleError(t, fs, "a signed handle", signed.AppendHandle(nil, file, alpha), nfs4.NFS4ERR_BADHANDLE)
	wantHandleError(t, fs, "a handle of no known size", fh[:4], nfs4.NFS4ERR_BADHANDLE)
}

func TestShortHandleSecretRejected(t *testing.T) {
	if _, err := NewExportedTernVFS(exportTree(t), []string{"/projects/alpha"}, nil, testHandleSecret[:MinHandleSecretSize-1]); err == nil {
		t.Error("short secret accepted")
	}
}

// The handle of a directory that is now excluded is stale, signed or not.
func TestExcludedDirectoryHandles(t *testing.T) {
	inner := exportTree(t)
	for _, secret := range [][]byte{testHandleSecret, nil} {
		before := signedExports(t, inner, []string{"/projects"}, secret)
		projects := lookupPath(t, before, "/projects")
		alpha := lookupPath(t, before, "/projects/alpha")
		export := before.ExportVia(0, projects)
		alphaFH := before.AppendHandle(nil, alpha, export)

		fs, err := NewExportedTernVFS(inner, []string{"/projects"}, []string{"/projects/alpha"}, secret)
		if err != nil {
			t.Fatal(err)
		}
		wantHandleError(t, fs, "the excluded directory", alphaFH, nfs4.NFS4ERR_STALE)
	}
}
