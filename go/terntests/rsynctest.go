// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package main

import (
	"errors"
	"fmt"
	"github.com/XTXMarkets/ternfs/go/core/log"
	"os"
	"os/exec"
	"path"
)

type rsyncTestOpts struct {
	numDirs     uint32
	numFiles    uint32
	maxFileSize uint64
}

func dirName(mountPoint string, i int) string {
	return path.Join(mountPoint, fmt.Sprintf("dir_%v", i))
}

func rsyncTest(
	l *log.Logger,
	opts *rsyncTestOpts,
	mountPoint string,
) {
	tmpDir1, err := os.MkdirTemp("", "tern-rsynctest.")
	if err != nil {
		panic(err)
	}
	defer func() {
		os.RemoveAll(tmpDir1)
	}()
	// create directories
	for i := 0; i < int(opts.numDirs); i++ {
		if err := os.Mkdir(dirName(tmpDir1, i), 0777); err != nil {
			panic(err)
		}
	}
	// create files
	rand := newChaCha8(0)
	buf := []byte{}
	for i := 0; i < int(opts.numFiles); i++ {
		dirIx := uint32(rand.Uint64()) % (opts.numDirs + 1)
		var dir string
		if dirIx == 0 {
			dir = tmpDir1
		} else {
			dir = dirName(tmpDir1, int(dirIx-1))
		}
		size := rand.Uint64() % opts.maxFileSize
		buf = ensureLen(buf, int(size))
		rand.Read(buf)
		if err := os.WriteFile(path.Join(dir, fmt.Sprintf("file_%v", i)), buf, 0666); err != nil {
			panic(err)
		}
	}
	// rsync into mountpoint
	rsyncCmd := exec.Command("rsync", "-rv", tmpDir1+"/", mountPoint+"/")
	rsyncCmd.Stdout = l.Sink(log.INFO)
	rsyncCmd.Stderr = l.Sink(log.INFO)
	if err := rsyncCmd.Run(); err != nil {
		// The mount refuses chmod, which rsync >= 3.2.8 reports as a partial
		// transfer (23). The diff below still checks the data.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 23 {
			panic(err)
		}
	}
	// diff directories
	diffCmd := exec.Command("diff", "-rq", tmpDir1, mountPoint)
	diffCmd.Stdout = l.Sink(log.INFO)
	diffCmd.Stderr = l.Sink(log.INFO)
	if err := diffCmd.Run(); err != nil {
		panic(err)
	}
}
