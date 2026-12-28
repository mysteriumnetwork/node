/*
 * Copyright (C) 2017 The "MysteriumNetwork/node" Authors.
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

package tequilapi

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mysteriumnetwork/node/core/node"

	"github.com/gin-gonic/gin"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalAPIServerPortIsAsExpected(t *testing.T) {
	listener, err := net.Listen("tcp", "localhost:31337")
	assert.Nil(t, err)

	server, err := NewServer(listener, *node.GetOptions(), nil, []func(e *gin.Engine) error{})
	assert.NoError(t, err)

	server.StartServing()

	address, err := server.Address()
	assert.NoError(t, err)

	port := strings.Split(address, ":")[1]
	assert.Equal(t, "31337", port)

	server.Stop()
	server.Wait()
}

func TestStopBeforeStartingListeningDoesNotCausePanic(t *testing.T) {
	listener, err := net.Listen("tcp", "localhost:31337")
	assert.Nil(t, err)
	server, err := NewServer(listener, *node.GetOptions(), nil, []func(e *gin.Engine) error{})
	assert.NoError(t, err)
	server.Stop()
}

func startTestServer(t *testing.T, handler gin.HandlerFunc) (APIServer, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := NewServer(listener, *node.GetOptions(), nil, []func(e *gin.Engine) error{func(e *gin.Engine) error {
		e.GET("/test", handler)
		return nil
	}})
	require.NoError(t, err)
	server.StartServing()
	return server, "http://" + listener.Addr().String() + "/test"
}

func get(client *http.Client, url string) (string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestStoppedServerDoesNotAnswerOnOpenConnections(t *testing.T) {
	server, url := startTestServer(t, func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	client := &http.Client{Transport: &http.Transport{}}
	body, err := get(client, url)
	require.NoError(t, err)
	require.Equal(t, "ok", body)

	server.Stop()
	assert.NoError(t, server.Wait(), "the server was stopped on purpose")

	_, err = get(client, url)
	assert.Error(t, err)
	server.Stop() // must be safe to repeat
}

func TestWaitReportsFailedServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := NewServer(listener, *node.GetOptions(), nil, nil)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	server.StartServing()
	assert.Error(t, server.Wait())
}

func TestStopLetsRequestsInProgressFinish(t *testing.T) {
	started := make(chan struct{})
	server, url := startTestServer(t, func(c *gin.Context) {
		close(started)
		time.Sleep(100 * time.Millisecond)
		c.String(http.StatusOK, "ok")
	})
	type result struct {
		body string
		err  error
	}
	results := make(chan result, 1)
	go func() {
		body, err := get(&http.Client{Transport: &http.Transport{}}, url)
		results <- result{body, err}
	}()
	<-started
	server.Stop()

	got := <-results
	assert.NoError(t, got.err)
	assert.Equal(t, "ok", got.body)
}

func TestStopDoesNotWaitForEndlessRequests(t *testing.T) {
	started, ended := make(chan struct{}), make(chan struct{})
	server, url := startTestServer(t, func(c *gin.Context) {
		close(started)
		<-c.Request.Context().Done()
		close(ended)
	})
	go get(&http.Client{Transport: &http.Transport{}}, url)
	<-started
	begin := time.Now()
	server.Stop()

	assert.Less(t, time.Since(begin), stopTimeout+2*time.Second)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the request must be canceled")
	}
}
