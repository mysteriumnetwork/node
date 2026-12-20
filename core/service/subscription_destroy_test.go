/*
 * Copyright (C) 2026 The "MysteriumNetwork/node" Authors.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package service

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/p2p"
	"github.com/mysteriumnetwork/node/pb"
)

// destroyTestChannel is a p2p channel mock that remembers registered handlers.
type destroyTestChannel struct {
	mockP2PChannel
	mu       sync.Mutex
	handlers map[string]p2p.HandlerFunc
}

func (c *destroyTestChannel) Handle(topic string, handler p2p.HandlerFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[topic] = handler
}

func (c *destroyTestChannel) handler(topic string) p2p.HandlerFunc {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.handlers[topic]
}

// destroyTestContext is a minimal p2p.Context for calling a handler directly.
type destroyTestContext struct {
	req    *p2p.Message
	peerID identity.Identity
}

func (c *destroyTestContext) Request() *p2p.Message            { return c.req }
func (c *destroyTestContext) Error(err error) error            { return err }
func (c *destroyTestContext) OkWithReply(_ *p2p.Message) error { return nil }
func (c *destroyTestContext) OK() error                        { return nil }
func (c *destroyTestContext) PeerID() identity.Identity        { return c.peerID }

// syncBuffer is a log writer that is safe to read while the handler goroutine writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A consumer asks to destroy its session when it disconnects, also when the provider
// has already closed it, for example after failed pings or because the consumer started
// a newer session. That is not an error on the provider side and must not be logged as
// one; other destroy failures still are.
func TestSubscribeSessionDestroy_UnknownSessionIsNotLoggedAsError(t *testing.T) {
	logs := &syncBuffer{}
	original := log.Logger
	log.Logger = zerolog.New(logs).Level(zerolog.DebugLevel)
	defer func() { log.Logger = original }()

	consumer := identity.FromAddress("0x0000000000000000000000000000000000000001")
	manager := &SessionManager{sessionStorage: NewSessionPool(mocks.NewEventBus())}
	ch := &destroyTestChannel{handlers: make(map[string]p2p.HandlerFunc)}
	subscribeSessionDestroy(manager, ch)

	handler := ch.handler(p2p.TopicSessionDestroy)
	require.NotNil(t, handler)

	err := handler(&destroyTestContext{
		req:    p2p.ProtoMessage(&pb.SessionInfo{ConsumerID: consumer.Address, SessionID: "closed-session"}),
		peerID: consumer,
	})
	require.NoError(t, err)

	// Wait for the outcome of the destroy goroutine, logged either way.
	assert.Eventually(t, func() bool {
		out := logs.String()
		return strings.Contains(out, "Could not destroy session closed-session") ||
			strings.Contains(out, "Session closed-session is not active")
	}, time.Second, 10*time.Millisecond, "the destroy request is handled")
	assert.NotContains(t, logs.String(), `"level":"error"`, "a session that is already closed is not an error")
}
