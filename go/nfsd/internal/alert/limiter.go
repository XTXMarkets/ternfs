// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

// Package alert raises operator alerts for failures that put a client's
// data at risk, at a bounded rate.
package alert

import (
	"fmt"
	"sync"
	"time"
)

// Raiser delivers an alert. *log.Logger from the TernFS core package is one,
// and sends it to xmon.
type Raiser interface {
	RaiseAlert(format string, v ...any)
}

// DefaultInterval is the shortest time between two alerts of one kind.
const DefaultInterval = time.Minute

// Limiter raises at most one alert per kind per interval and counts the
// rest, so that a failing disk, which fails every request, raises one alert
// a minute rather than one per request. Sending an alert can block when
// xmon falls behind, and requests raise them. A nil Limiter, or one with no
// Raiser, raises nothing.
type Limiter struct {
	to       Raiser
	interval time.Duration
	now      func() time.Time

	mu    sync.Mutex
	kinds map[string]*kindState
}

type kindState struct {
	last       time.Time
	suppressed int
}

func NewLimiter(to Raiser, interval time.Duration) *Limiter {
	return &Limiter{to: to, interval: interval, now: time.Now, kinds: make(map[string]*kindState)}
}

// Raise raises an alert of kind, unless one was raised less than the
// interval ago. The next alert of that kind says how many were suppressed.
func (l *Limiter) Raise(kind string, format string, v ...any) {
	if l == nil || l.to == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	k := l.kinds[kind]
	if k == nil {
		k = &kindState{}
		l.kinds[kind] = k
	}
	if !k.last.IsZero() && now.Sub(k.last) < l.interval {
		k.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := k.suppressed
	k.last, k.suppressed = now, 0
	l.mu.Unlock()

	msg := fmt.Sprintf(format, v...)
	if suppressed > 0 {
		msg = fmt.Sprintf("%s (and %d more %s since the last alert)", msg, suppressed, kind)
	}
	l.to.RaiseAlert("%s: %s", kind, msg)
}
