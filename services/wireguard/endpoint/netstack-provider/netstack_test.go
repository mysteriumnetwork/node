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

package netstack_provider

import (
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func TestCloseWhilePacketsAreBeingSent(t *testing.T) {
	tunnel, _, ipStack, err := CreateNetTUNWithStack([]netip.Addr{netip.MustParseAddr("10.182.0.1")}, 0, 1420)
	require.NoError(t, err)

	consumer := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{10, 182, 0, 2}), Port: 5000}
	var senders sync.WaitGroup
	for i := 0; i < 10; i++ {
		conn, err := gonet.DialUDP(ipStack, nil, &consumer, ipv4.ProtocolNumber)
		require.NoError(t, err)
		senders.Add(1)
		go func() {
			defer senders.Done()
			for {
				if _, err := conn.Write([]byte("download")); err != nil {
					return
				}
			}
		}()
	}

	// WireGuard takes one packet. The others are still waiting when the session ends.
	packets, sizes := [][]byte{make([]byte, 1420)}, make([]int, 1)
	_, err = tunnel.Read(packets, sizes, 0)
	require.NoError(t, err)
	require.NoError(t, tunnel.Close())

	stopped := make(chan struct{})
	go func() {
		senders.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("a packet is still waiting after the session ended")
	}
	_, err = tunnel.Read(packets, sizes, 0)
	require.ErrorIs(t, err, os.ErrClosed)
}
