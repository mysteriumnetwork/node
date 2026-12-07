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

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/port"
)

func TestQuicServer_ListensOnPortFromPool(t *testing.T) {
	portRange := port.Range{Start: 41000, End: 41100}
	s := newTestServer(port.NewFixedRangePool(portRange))

	listenPort := startTestServer(t, s)

	assert.GreaterOrEqual(t, listenPort, portRange.Start)
	assert.LessOrEqual(t, listenPort, portRange.End)
}

func TestQuicServer_SkipsPoolPortTakenBeforeListen(t *testing.T) {
	ports, err := port.NewFixedRangePool(port.Range{Start: 42000, End: 43000}).AcquireMultiple(2)
	require.NoError(t, err)
	busy, free := ports[0].Num(), ports[1].Num()

	// Taken after the pool reported it as available.
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: busy})
	require.NoError(t, err)
	defer conn.Close()

	s := newTestServer(&sequencePool{ports: []int{busy, free}})

	assert.Equal(t, free, startTestServer(t, s))
}

func TestQuicServer_FailsWhenPoolIsExhausted(t *testing.T) {
	s := newTestServer(&sequencePool{})

	err := s.Start(context.Background())

	assert.ErrorContains(t, err, "could not acquire port for QUIC listener")
}

func newTestServer(pool port.ServicePortSupplier) *QuicServer {
	return &QuicServer{
		tlsc: &tls.Config{
			NextProtos: []string{"myst-communication", "myst-transport"},
			MinVersion: tls.VersionTLS13,
		},
		portPool: pool,
	}
}

func startTestServer(t *testing.T, s *QuicServer) int {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	go s.Start(ctx)

	listenPort, err := s.WaitForListenPort(ctx)
	require.NoError(t, err)

	p, err := strconv.Atoi(listenPort)
	require.NoError(t, err)

	return p
}

// sequencePool returns the given ports in order, regardless of their availability.
type sequencePool struct {
	ports []int
}

func (p *sequencePool) Acquire() (port.Port, error) {
	if len(p.ports) == 0 {
		return 0, errors.New("port pool is exhausted")
	}

	next := p.ports[0]
	p.ports = p.ports[1:]

	return port.Port(next), nil
}

func (p *sequencePool) AcquireMultiple(n int) ([]port.Port, error) {
	return nil, fmt.Errorf("not implemented")
}
