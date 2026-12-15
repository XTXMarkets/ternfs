// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

package client

import (
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"

	"github.com/XTXMarkets/ternfs/go/core/log"
	"github.com/XTXMarkets/ternfs/go/core/timing"
	"github.com/XTXMarkets/ternfs/go/msgs"
)

func proofFor(blockId msgs.BlockId) (proof [8]byte) {
	binary.LittleEndian.PutUint64(proof[:], uint64(blockId))
	return proof
}

func readEraseReq(t *testing.T, conn net.Conn) msgs.BlockId {
	t.Helper()
	var hdr struct {
		Protocol       uint32
		BlockServiceId msgs.BlockServiceId
		Kind           uint8
	}
	if err := binary.Read(conn, binary.LittleEndian, &hdr); err != nil {
		t.Fatalf("reading request header: %v", err)
	}
	var req msgs.EraseBlockReq
	if err := req.Unpack(conn); err != nil {
		t.Fatalf("reading request: %v", err)
	}
	return req.BlockId
}

func writeEraseResp(conn net.Conn, blockId msgs.BlockId) {
	binary.Write(conn, binary.LittleEndian, msgs.BLOCKS_RESP_PROTOCOL_VERSION)
	conn.Write([]byte{uint8(msgs.ERASE_BLOCK)})
	resp := msgs.EraseBlockResp{Proof: proofFor(blockId)}
	resp.Pack(conn)
}

func waitCompletion(t *testing.T, ch chan *BlockCompletion) *BlockCompletion {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for completion")
		return nil
	}
}

// Erase 1 times out, then its response arrives late. Erase 2 is written while the
// request processor still sees the conn as healthy (in prod: written while other
// requests were in flight, which skips connCheck and renews the deadline). Erase 2
// must never complete with erase 1's proof.
func TestEraseDelayedResponseNotReusedByNextRequest(t *testing.T) {
	logFile, err := os.CreateTemp(t.TempDir(), "client-log")
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	logger := log.NewLogger(logFile, &log.LoggerOptions{})

	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	clientConn, err := net.DialTCP("tcp4", nil, l.Addr().(*net.TCPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer clientConn.Close()
	srvConn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer srvConn.Close()

	timeouts := timing.NewReqTimeouts(10*time.Millisecond, time.Second, time.Second, 2, 0)
	proc := &blocksProcessor{
		inFlightReqChan: make(chan clientBlockResponseWithGeneration, 4),
		what:            "erase",
		timeout:         &timeouts,
		_conn:           &blocksProcessorConn{},
	}
	conn := proc.storeConn(clientConn)
	go proc.processResponses(logger)
	defer close(proc.inFlightReqChan)

	send := func(blockId msgs.BlockId, deadline time.Duration) chan *BlockCompletion {
		ch := make(chan *BlockCompletion, 1)
		req := &msgs.EraseBlockReq{BlockId: blockId}
		clientConn.SetDeadline(time.Now().Add(deadline))
		writeBlocksRequest(logger, clientConn, 42, req) // may fail once the conn is closed
		proc.inFlightReqChan <- clientBlockResponseWithGeneration{
			generation: conn.generation,
			resp:       &clientBlockResponse{req: req, resp: &msgs.EraseBlockResp{}, completionChan: ch},
		}
		return ch
	}

	const block1, block2 = msgs.BlockId(1), msgs.BlockId(2)
	ch1 := send(block1, 50*time.Millisecond)
	if got := readEraseReq(t, srvConn); got != block1 {
		t.Fatalf("server got block %v, want %v", got, block1)
	}
	if c := waitCompletion(t, ch1); c.Error == nil {
		t.Fatalf("expected erase 1 to time out, got %+v", c.Resp)
	}
	writeEraseResp(srvConn, block1) // late
	time.Sleep(20 * time.Millisecond)

	ch2 := send(block2, time.Second)
	go func() {
		srvConn.SetDeadline(time.Now().Add(time.Second))
		var buf [64]byte
		if n, err := srvConn.Read(buf[:]); err == nil && n > 0 {
			writeEraseResp(srvConn, block2)
		}
	}()
	c := waitCompletion(t, ch2)
	if c.Error != nil {
		return // conn was discarded; the caller retries on a fresh one
	}
	if got, want := c.Resp.(*msgs.EraseBlockResp).Proof, proofFor(block2); got != want {
		t.Fatalf("erase 2 got proof %v, want %v (stale proof of erase 1)", got, want)
	}
}
