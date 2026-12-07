// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package server

import (
	"sync"

	"github.com/XTXMarkets/ternfs/go/nfsd/internal/clientrecords"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/nfs4"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// compoundState tracks the current/saved filehandle during COMPOUND execution.
type compoundState struct {
	currentID    vfs.InodeID
	currentIDSet bool
	savedID      vfs.InodeID
	savedIDSet   bool
	// currentExport and savedExport are the exports of currentID and
	// savedID (vfs.ExportedTernVFS.ExportVia), which their filehandles
	// carry.
	currentExport vfs.InodeID
	savedExport   vfs.InodeID
	principal     clientrecords.Principal
	connection    *rpcConnection
	replyBudget   uint32

	// session and clientID come from the compound's SEQUENCE, as do the
	// slot it claimed and its sequence number, for intents.
	session     *session
	clientID    uint64
	slot        *sessionSlot
	slotID, seq uint32
	// replay is the intent a restored slot held for this request, when the
	// request is being run again after a restart (replay_decide.go).
	replay replayState
	// opIndex is the index in the compound of the operation being run.
	// intentOp is one more than the index of the operation whose intent is
	// on the slot, written or restored, and 0 when there is none.
	opIndex, intentOp int
	// mutated: a mutating operation of this compound has been permitted
	// to run, so a later one removes the session's file (mutationGate).
	mutated bool

	// afterReply collects work for after the reply is written.
	afterReply *[]func()
	// holds releases the running operation's locks (hold).
	holds []func()

	// currentStateID is the stateid returned by the last OPEN, CLOSE or
	// OPEN_DOWNGRADE, substituted for the special current stateid
	// (RFC 8881 section 16.2.3.1.2). Changing the current filehandle clears it.
	currentStateID    nfs4.StateID
	currentGeneration uint32
	currentStateIDSet bool
	savedStateID      nfs4.StateID
	savedGeneration   uint32
	savedStateIDSet   bool
}

// setCurrentFH changes the current filehandle to inode id of export.
// Operations which do so without producing a stateid invalidate the
// current stateid.
func (st *compoundState) setCurrentFH(id vfs.InodeID, export vfs.InodeID) {
	st.currentID = id
	st.currentExport = export
	st.currentIDSet = true
	st.currentStateIDSet = false
}

func (st *compoundState) setCurrentStateID(id nfs4.StateID, generation uint32) {
	st.currentStateID = id
	st.currentGeneration = generation
	st.currentStateIDSet = true
}

// isCurrentStateID reports the special stateid meaning the compound's
// current stateid: seqid 1, other all zero.
func isCurrentStateID(stateid nfs4.Stateid4) bool {
	if stateid.Seqid() != 1 {
		return false
	}
	for i := 0; i < 12; i++ {
		if stateid.Other(i) != 0 {
			return false
		}
	}
	return true
}

// resolveStateID substitutes the compound's current stateid for the special
// current stateid. It returns the stateid to use and false if no current
// stateid is set.
func (st *compoundState) resolveStateID(stateid nfs4.Stateid4) (nfs4.Stateid4, bool) {
	if !isCurrentStateID(stateid) {
		return stateid, true
	}
	if !st.currentStateIDSet {
		return stateid, false
	}
	_, resolved := nfs4.StartStateid4(nil)
	writeStateID(resolved, st.currentGeneration, st.currentStateID)
	return resolved, true
}

func isSpecialStateID(stateid nfs4.Stateid4) bool {
	seqid := stateid.Seqid()
	allZero := seqid == 0
	allOne := seqid == ^uint32(0)
	for i := 0; i < 12; i++ {
		allZero = allZero && stateid.Other(i) == 0
		allOne = allOne && stateid.Other(i) == 0xff
	}
	return allZero || allOne
}

// hold registers unlock with the compound and returns an idempotent early
// release. compoundBody releases the rest when the operation returns or,
// when it ends the compound, once its reply is recorded.
func (st *compoundState) hold(unlock func()) func() {
	release := sync.OnceFunc(unlock)
	st.holds = append(st.holds, release)
	return release
}

// releaseHolds releases the running operation's locks, last taken first.
func (st *compoundState) releaseHolds() {
	holds := st.holds
	st.holds = nil
	for i := len(holds) - 1; i >= 0; i-- {
		holds[i]()
	}
}

// later runs f after the compound's reply is written, or at once for a
// compound with no transport.
func (st *compoundState) later(f func()) {
	if st.afterReply == nil {
		f()
		return
	}
	*st.afterReply = append(*st.afterReply, f)
}
