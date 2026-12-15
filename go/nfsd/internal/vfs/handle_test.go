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
	if id, err := fs.ResolveHandle(fh); err != nfs4.Error(status) {
		t.Errorf("%s: resolved to inode %v, %v; want %s", what, id, err, nfs4.Nfsstat4Name(status))
	}
}

// With a handle secret a client reaches an inode only with a handle the
// server gave out.
func TestSignedHandles(t *testing.T) {
	inner := exportTree(t)
	exports := []string{"/projects/alpha", "/projects/other"}
	fs := signedExports(t, inner, exports, testHandleSecret)
	file := lookupPath(t, fs, "/projects/alpha/file")
	top := lookupPath(t, inner, "/top")

	fileFH := fs.AppendHandle(nil, file)
	if len(fileFH) != fs.HandleSize() {
		t.Errorf("handle of %d bytes, want %d", len(fileFH), fs.HandleSize())
	}
	// The server that gave the handle out accepts it. So does one with the
	// same secret, whatever its exports: after a restart, on another
	// server of a pool, or after the exports changed.
	for _, server := range []*ExportedTernVFS{
		fs,
		signedExports(t, inner, exports, testHandleSecret),
		signedExports(t, inner, []string{"/projects"}, testHandleSecret),
	} {
		if id, err := server.ResolveHandle(fileFH); err != nil || id != file {
			t.Errorf("resolved to inode %v, %v", id, err)
		}
	}

	wantHandleError(t, fs, "a bare inode id", InodeIDToFH(file), nfs4.NFS4ERR_BADHANDLE)
	wantHandleError(t, fs, "a handle of no known size", fileFH[:20], nfs4.NFS4ERR_BADHANDLE)
	// A client holding a handle cannot make one for an inode it guessed.
	forged := bytes.Clone(fileFH)
	copy(forged, InodeIDToFH(top))
	wantHandleError(t, fs, "a handle with another inode id", forged, nfs4.NFS4ERR_BADHANDLE)
	forged = bytes.Clone(fileFH)
	forged[len(forged)-1] ^= 1
	wantHandleError(t, fs, "a handle with another MAC", forged, nfs4.NFS4ERR_BADHANDLE)
	changed := signedExports(t, inner, exports, bytes.Repeat([]byte{0x07}, 32))
	wantHandleError(t, changed, "a handle signed with a changed secret", fileFH, nfs4.NFS4ERR_BADHANDLE)
}

// Without a handle secret a filehandle is the bare inode id.
func TestUnsignedHandles(t *testing.T) {
	inner := exportTree(t)
	fs := signedExports(t, inner, []string{"/projects/alpha"}, nil)
	file := lookupPath(t, fs, "/projects/alpha/file")
	fh := fs.AppendHandle(nil, file)
	if !bytes.Equal(fh, InodeIDToFH(file)) {
		t.Errorf("handle %x, want the inode id", fh)
	}
	if id, err := fs.ResolveHandle(fh); err != nil || id != file {
		t.Errorf("resolved to inode %v, %v", id, err)
	}
	// A handle from when there was a secret.
	signed := signedExports(t, inner, []string{"/projects/alpha"}, testHandleSecret)
	wantHandleError(t, fs, "a signed handle", signed.AppendHandle(nil, file), nfs4.NFS4ERR_BADHANDLE)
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
		alphaFH := before.AppendHandle(nil, lookupPath(t, before, "/projects/alpha"))

		fs, err := NewExportedTernVFS(inner, []string{"/projects"}, []string{"/projects/alpha"}, secret)
		if err != nil {
			t.Fatal(err)
		}
		wantHandleError(t, fs, "the excluded directory", alphaFH, nfs4.NFS4ERR_STALE)
	}
}
