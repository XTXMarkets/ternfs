// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package alert

import (
	"fmt"
	"testing"
	"time"
)

type recorder []string

func (r *recorder) RaiseAlert(format string, v ...any) { *r = append(*r, fmt.Sprintf(format, v...)) }

func TestLimiterRaisesOnePerKindPerInterval(t *testing.T) {
	var got recorder
	l := NewLimiter(&got, time.Minute)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }

	l.Raise("staging write", "inode %d", 1)
	l.Raise("staging write", "inode %d", 2)
	l.Raise("staging write", "inode %d", 3)
	l.Raise("publication", "inode %d", 4)
	now = now.Add(time.Minute)
	l.Raise("staging write", "inode %d", 5)
	l.Raise("staging write", "inode %d", 6)

	want := []string{
		"staging write: inode 1",
		"publication: inode 4",
		"staging write: inode 5 (and 2 more staging write since the last alert)",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("alerts:\n got %q\nwant %q", got, want)
	}
}
