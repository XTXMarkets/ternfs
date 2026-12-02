// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

// These tests send requests from several goroutines at once, which races on
// the retry jitter's random number generator in timing.ReqTimeouts.
//go:build !race

package client

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XTXMarkets/ternfs/go/core/log"
	"github.com/XTXMarkets/ternfs/go/core/timing"
	"github.com/XTXMarkets/ternfs/go/msgs"
)

// metadataSocketsClient makes a client whose metadata sockets send through
// send, which is told which socket a packet went out of.
func metadataSocketsClient(t *testing.T, timeouts timing.ReqTimeouts, sockets int, send func(socket int, packet []byte) ([]byte, error)) (*Client, *log.Logger) {
	t.Helper()
	shardTimeout, cdcTimeout := timeouts, timeouts
	c := &Client{shardTimeout: &shardTimeout, cdcTimeout: &cdcTimeout}
	c.SetAddrs(metadataTestAddrs, &[256]msgs.AddrsInfo{metadataTestAddrs})
	logger := log.NewLogger(os.Stderr, &log.LoggerOptions{Level: log.ERROR})
	for i := 0; i < sockets; i++ {
		sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		cm := &clientMetadata{sock: &metadataSendTestSocket{UDPConn: sock, send: func(packet []byte, _ *net.UDPAddr) ([]byte, error) {
			return send(i, packet)
		}}}
		if err := cm.init(logger, c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cm.close)
		c.metadataSockets = append(c.metadataSockets, cm)
	}
	return c, logger
}

func TestMetadataRetriesStayOnTheirSocket(t *testing.T) {
	var mu sync.Mutex
	socketsOf := map[uint64]map[int]bool{}
	timeouts := timing.ReqTimeouts{Initial: 10 * time.Millisecond, Max: 10 * time.Millisecond, Overall: 5 * time.Second, Growth: 1}
	c, logger := metadataSocketsClient(t, timeouts, 2, func(socket int, packet []byte) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		id := binary.LittleEndian.Uint64(packet[4:])
		first := socketsOf[id] == nil
		if first {
			socketsOf[id] = map[int]bool{}
		}
		socketsOf[id][socket] = true
		if first {
			return nil, nil // lose the first attempt
		}
		return metadataRetryReply(packet, 0), nil
	})
	var dones []<-chan error
	for i := 0; i < 20; i++ {
		dones = append(dones, testMetadataRequest(c, logger, "shard", fmt.Sprint(i)))
	}
	for _, done := range dones {
		if err := receiveMetadata(t, done); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for id, sockets := range socketsOf {
		if len(sockets) != 1 {
			t.Errorf("request %v went out of sockets %v", id, sockets)
		}
	}
}

func TestMetadataBusySocketSpillsOver(t *testing.T) {
	sending := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var spilled atomic.Bool
	c, logger := metadataSocketsClient(t, DefaultShardTimeout, 2, func(socket int, packet []byte) ([]byte, error) {
		if socket == 0 {
			once.Do(func() {
				close(sending)
				<-release
			})
		} else {
			spilled.Store(true)
		}
		return metadataRetryReply(packet, 0), nil
	})
	blocked := testMetadataRequest(c, logger, "shard", "blocked")
	receiveMetadata(t, sending)
	// Socket 0's sender is stuck, so its queue grows and the next request
	// after this one goes to socket 1.
	queued := testMetadataRequest(c, logger, "shard", "queued")
	for len(c.metadataSockets[0].incoming) == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := receiveMetadata(t, testMetadataRequest(c, logger, "shard", "spilled")); err != nil {
		t.Fatal(err)
	}
	if !spilled.Load() {
		t.Fatal("request did not go out of the idle socket")
	}
	close(release)
	for _, done := range []<-chan error{blocked, queued} {
		if err := receiveMetadata(t, done); err != nil {
			t.Fatal(err)
		}
	}
}
