// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"time"
)

// nfsFunctionalTest runs nfsd's functional scripts (go/nfsd/test/functional)
// in scriptsDir against the mount. Each script works in its own directory
// below the mount and keeps it when it fails. Stdin is /dev/null: vim -es
// waits on a terminal after an error.
func nfsFunctionalTest(scriptsDir string, mnt string) {
	runAll := path.Join(scriptsDir, "run-all.sh")
	if _, err := os.Stat(runAll); err != nil {
		panic(fmt.Errorf("nfs functional scripts: %w", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, runAll, mnt)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic(fmt.Errorf("nfs functional scripts in %s failed: %w", scriptsDir, err))
	}
}
