// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package staging

import (
	"errors"
	"os"
	"sync/atomic"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/alert"
)

// IOErrorKind is the staging disk operation that failed.
type IOErrorKind int

const (
	IOErrorOpen       IOErrorKind = iota // creating or reopening a staging file
	IOErrorWrite                         // writing or truncating staged data
	IOErrorRead                          // reading staged data back
	IOErrorSync                          // fsync of staged data or of the staging directory
	IOErrorMetadata                      // saving a sidecar
	IOErrorQuarantine                    // moving a failed staging into quarantine
	NumIOErrorKinds
)

var ioErrorKindNames = [NumIOErrorKinds]string{"open", "write", "read", "sync", "metadata", "quarantine"}

func (k IOErrorKind) String() string { return ioErrorKindNames[k] }

// IOErrors are the store's cumulative counts of failed disk operations by
// kind, and of staging files failed into quarantine.
type IOErrors struct {
	Errors      [NumIOErrorKinds]uint64
	Quarantined uint64
}

// ioErrors counts failed disk operations on the staging directory and
// raises an alert for each kind, at the limiter's rate. Every file of a
// store shares its store's.
type ioErrors struct {
	counts      [NumIOErrorKinds]atomic.Uint64
	quarantined atomic.Uint64
	alerts      *alert.Limiter
}

// record counts a failed disk operation and alerts. A closed descriptor
// is this process's own state, not the disk's, and is not counted.
func (e *ioErrors) record(kind IOErrorKind, path string, err error) {
	if errors.Is(err, os.ErrClosed) {
		return
	}
	e.counts[kind].Add(1)
	e.alerts.Raise("staging "+kind.String()+" failed", "%s: %v", path, err)
}

func (e *ioErrors) snapshot() IOErrors {
	var out IOErrors
	for i := range e.counts {
		out.Errors[i] = e.counts[i].Load()
	}
	out.Quarantined = e.quarantined.Load()
	return out
}

// IOErrors returns the store's failed disk operation counts.
func (s *LocalStore) IOErrors() IOErrors { return s.ioErrors.snapshot() }

// SetAlerts makes the store alert on failed disk operations. Call it
// before the store is used.
func (s *LocalStore) SetAlerts(l *alert.Limiter) { s.ioErrors.alerts = l }
