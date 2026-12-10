// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package cleanup

import (
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/XTXMarkets/ternfs/go/msgs"
)

func TestBlockServiceLoadSheddingIsTolerable(t *testing.T) {
	for _, err := range []error{msgs.TIMEOUT, fmt.Errorf("wrapped: %w", msgs.TIMEOUT)} {
		if !errIsTolerable(nil, 0, err) {
			t.Errorf("%v should be tolerable", err)
		}
	}
}

func TestDroppedConnIsTolerable(t *testing.T) {
	for _, err := range []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		&net.OpError{Op: "read", Net: "tcp", Err: net.ErrClosed},
	} {
		if !errIsTolerable(nil, 0, err) {
			t.Errorf("%v should be tolerable", err)
		}
	}
}
