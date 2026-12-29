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
package cmd

import (
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/connection"
	"github.com/mysteriumnetwork/node/core/node"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/session/pingpong"
	"github.com/mysteriumnetwork/node/tequilapi"
)

type closingSessions struct {
	connection.MultiManager
	disconnect func()
	err        error
}

func (m *closingSessions) Disconnect(int) error {
	m.disconnect()
	return m.err
}

type noopNodePart struct{}

func (noopNodePart) Publish(string, interface{}) {}
func (noopNodePart) Serve()                      {}
func (noopNodePart) SwitchUI(string)             {}
func (noopNodePart) Start()                      {}
func (noopNodePart) Stop()                       {}

func TestNodeStopsAPIBeforeClosingSessions(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := tequilapi.NewServer(listener, *node.GetOptions(), nil, []func(*gin.Engine) error{func(e *gin.Engine) error {
		e.GET("/connection", func(c *gin.Context) { c.String(http.StatusOK, "Connected") })
		return nil
	}})
	require.NoError(t, err)

	client := &http.Client{Transport: &http.Transport{}} // keeps its connection open
	request := func() error {
		resp, err := client.Get("http://" + listener.Addr().String() + "/connection")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}

	closing, closed := make(chan struct{}), make(chan struct{})
	var sessionsClosed atomic.Bool
	sessions := &closingSessions{disconnect: func() {
		close(closing)
		<-closed
		sessionsClosed.Store(true)
	}}
	n := NewNode(sessions, server, noopNodePart{}, noopNodePart{}, noopNodePart{})
	require.NoError(t, n.Start())
	require.NoError(t, request())

	waited := make(chan struct{})
	go func() {
		n.Wait()
		assert.True(t, sessionsClosed.Load(), "the process exits after Wait, so it must not return earlier")
		close(waited)
	}()
	killed := make(chan error, 1)
	go func() { killed <- n.Kill() }()

	<-closing
	assert.Error(t, request(), "the API must be gone when the first session closes")
	select {
	case <-waited:
	case <-time.After(100 * time.Millisecond):
	}
	close(closed)
	require.NoError(t, <-killed)
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait must return after Kill")
	}
}

func TestShutdownCleansUpOnce(t *testing.T) {
	closing, closed := make(chan struct{}, 2), make(chan struct{})
	sessions := &closingSessions{
		disconnect: func() {
			closing <- struct{}{}
			<-closed
		},
		err: errors.New("session is stuck"),
	}
	di := &Dependencies{Node: NewNode(sessions, tequilapi.NewNoopAPIServer(), noopNodePart{}, noopNodePart{}, noopNodePart{})}

	results := make(chan error, 2)
	go func() { results <- di.Shutdown() }()
	<-closing
	go func() { results <- di.Shutdown() }()
	select {
	case <-results:
		t.Fatal("the process exits after Shutdown, so it must not return before the cleanup is done")
	case <-time.After(100 * time.Millisecond):
	}
	close(closed)
	for range 2 {
		assert.ErrorIs(t, <-results, sessions.err)
	}
	assert.Empty(t, closing, "the cleanup must not run again")
}

func TestShutdownStopsConsumerBalanceTracker(t *testing.T) {
	bus := eventbus.New()
	tracker := pingpong.NewConsumerBalanceTracker(bus, nil, pingpong.NewConsumerTotalsStorage(bus), nil, nil, nil, nil, nil, pingpong.ConsumerBalanceTrackerConfig{})

	require.NoError(t, (&Dependencies{ConsumerBalanceTracker: tracker}).Shutdown())

	assert.NotPanics(t, func() { tracker.ForceBalanceUpdate(1, identity.FromAddress(testIdentity)) },
		"a running tracker uses its dependencies, which are missing here")
}
