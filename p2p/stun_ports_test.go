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

package p2p

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/pion/stun"
	"github.com/stretchr/testify/assert"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/identity"
)

// testPortShift is an example: the router sends traffic from local port P out with source port
// P+1000, as a router that changes the source port does.
const testPortShift = 1000

type stunEventRecorder struct {
	mu       sync.Mutex
	natTypes []string
}

func (r *stunEventRecorder) Publish(topic string, data interface{}) {
	if s, ok := data.(STUNDetectionStatus); ok {
		r.mu.Lock()
		r.natTypes = append(r.natTypes, s.NATType)
		r.mu.Unlock()
	}
}

// fakeSTUNServer answers every binding request on loopback with XOR-MAPPED-ADDRESS
// 127.0.0.1:mapPort(source port). No network outside the machine is used.
func fakeSTUNServer(t *testing.T, mapPort func(src int) int) string {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := c.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if err := req.Decode(); err != nil {
				continue
			}
			resp, err := stun.Build(stun.NewTransactionIDSetter(req.TransactionID), stun.BindingSuccess,
				&stun.XORMappedAddress{IP: net.IPv4(127, 0, 0, 1), Port: mapPort(from.Port)})
			if err != nil {
				continue
			}
			_, _ = c.WriteToUDP(resp.Raw, from)
		}
	}()
	return c.LocalAddr().String()
}

// useShiftingSTUNServers points the node at two fake STUN servers that both see the source port
// shifted by testPortShift, which the node reports as "restricted".
func useShiftingSTUNServers(t *testing.T) {
	t.Helper()
	shift := func(p int) int { return p + testPortShift }
	servers := []string{fakeSTUNServer(t, shift), fakeSTUNServer(t, shift)}
	config.Current.SetDefault(config.FlagSTUNservers.Name, servers)
	t.Cleanup(func() { config.Current.SetDefault(config.FlagSTUNservers.Name, []string{}) })
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	c.Close()
	return p
}

// When the router changes the source port, stunPorts reports "restricted" and returns the port
// the STUN servers saw instead of the local port. In 1.40.0 the provider announces this result to
// the consumer for every traversal method (p2p/listener.go, providerStartConfigExchange), also when
// manual port forwarding or UPnP made the local port reachable.
func TestStunPorts_restrictedReturnsSTUNPort(t *testing.T) {
	useShiftingSTUNServers(t)
	local := freeUDPPort(t)
	events := &stunEventRecorder{}

	ports := stunPorts(identity.FromAddress("0x0000000000000000000000000000000000000001"), events, local)

	assert.Equal(t, []int{local + testPortShift}, ports)
	assert.Equal(t, []string{"restricted"}, events.natTypes)
}

// With manual port forwarding or UPnP (no start function) the provider announces the local ports,
// which passed the global reachability check, not the port STUN saw. STUN still runs, so the NAT
// type is still reported.
func TestAdvertisedPorts_forwardedPortsKeepLocalPorts(t *testing.T) {
	useShiftingSTUNServers(t)
	local := freeUDPPort(t)
	events := &stunEventRecorder{}

	ports := advertisedPorts(identity.FromAddress("0x0000000000000000000000000000000000000001"), events, []int{local}, nil)

	assert.Equal(t, []int{local}, ports)
	assert.Equal(t, []string{"restricted"}, events.natTypes)
}

// Hole punching (a start function) keeps the ports STUN saw, as before.
func TestAdvertisedPorts_holePunchingKeepsSTUNPorts(t *testing.T) {
	useShiftingSTUNServers(t)
	local := freeUDPPort(t)
	events := &stunEventRecorder{}
	start := func(ctx context.Context, peerIP string, peerPorts, localPorts []int) ([]*net.UDPConn, error) {
		return nil, nil
	}

	ports := advertisedPorts(identity.FromAddress("0x0000000000000000000000000000000000000001"), events, []int{local}, start)

	assert.Equal(t, []int{local + testPortShift}, ports)
	assert.Equal(t, []string{"restricted"}, events.natTypes)
}

// When the router keeps the port, STUN sees the local port and nothing changes for any method.
func TestAdvertisedPorts_routerKeepsPortSameForAllMethods(t *testing.T) {
	same := func(p int) int { return p }
	config.Current.SetDefault(config.FlagSTUNservers.Name, []string{fakeSTUNServer(t, same), fakeSTUNServer(t, same)})
	t.Cleanup(func() { config.Current.SetDefault(config.FlagSTUNservers.Name, []string{}) })
	local := freeUDPPort(t)
	start := func(ctx context.Context, peerIP string, peerPorts, localPorts []int) ([]*net.UDPConn, error) {
		return nil, nil
	}
	id := identity.FromAddress("0x0000000000000000000000000000000000000001")

	assert.Equal(t, []int{local}, advertisedPorts(id, &stunEventRecorder{}, []int{local}, nil))
	assert.Equal(t, []int{local}, advertisedPorts(id, &stunEventRecorder{}, []int{local}, start))
}
