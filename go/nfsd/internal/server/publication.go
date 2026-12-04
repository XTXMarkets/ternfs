// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"sync"
	"sync/atomic"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// publications records, by name, the staging inode a CLOSE is linking at
// that name in its first attempt, for the client whose CLOSE it is. An entry
// lives inside the CLOSE's hold of the name's pathname lock, so there is at
// most one per name. It is not persisted.
type publications struct {
	// count is the number of entries, so that a lookup in an empty table
	// takes no lock.
	count   atomic.Int64
	mu      sync.Mutex
	entries map[mutationTarget]publication
}

type publication struct {
	clientID uint64
	id       vfs.InodeID
}

// begin records that clientID's CLOSE is publishing id at target, and
// returns the function that ends the entry.
func (p *publications) begin(target mutationTarget, clientID uint64, id vfs.InodeID) func() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.entries == nil {
		p.entries = make(map[mutationTarget]publication)
	}
	entry := publication{clientID: clientID, id: id}
	if _, ok := p.entries[target]; !ok {
		p.count.Add(1)
	}
	p.entries[target] = entry
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.entries[target] == entry {
			delete(p.entries, target)
			p.count.Add(-1)
		}
	}
}

// lookup returns the inode clientID's CLOSE is publishing at name in dirID.
func (p *publications) lookup(clientID uint64, dirID vfs.InodeID, name string) (vfs.InodeID, bool) {
	if p.count.Load() == 0 {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.entries[mutationTarget{dirID: dirID, name: name}]
	if !ok || entry.clientID != clientID {
		return 0, false
	}
	return entry.id, true
}

// lookupName returns the inode clientID sees at name in dirID: the staging
// inode a CLOSE of its own is publishing there, else what the backend names.
func (s *Server) lookupName(clientID uint64, dirID vfs.InodeID, name string) (vfs.InodeID, error) {
	if id, ok := s.publications.lookup(clientID, dirID, name); ok {
		return id, nil
	}
	return s.fs.Lookup(dirID, name)
}
