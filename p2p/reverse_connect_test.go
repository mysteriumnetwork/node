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
	"crypto/rand"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kcp "github.com/xtaci/kcp-go/v5"

	"github.com/mysteriumnetwork/node/core/port"
	"github.com/mysteriumnetwork/node/router"
)

type reverseTestKeys struct {
	providerPub, consumerPub   PublicKey
	providerPriv, consumerPriv PrivateKey
}

func newReverseTestKeys(t *testing.T) reverseTestKeys {
	t.Helper()

	var keys reverseTestKeys
	var err error
	keys.providerPub, keys.providerPriv, err = GenerateKey()
	require.NoError(t, err)
	keys.consumerPub, keys.consumerPriv, err = GenerateKey()
	require.NoError(t, err)
	return keys
}

func TestReverseConnect_ConsumerLearnsProviderAddress(t *testing.T) {
	keys := newReverseTestKeys(t)
	consumerPorts := acquireTestPorts(t, 2)
	providerPorts := acquireTestPorts(t, 2)

	listeners, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)

	provider := connectProviderAsync(keys, consumerPorts, providerPorts)
	consumerConns, providerConns := awaitReverseConnect(t, listeners, keys, provider)

	require.Len(t, consumerConns, 2)
	for i := range consumerConns {
		assert.Equal(t, consumerPorts[i], consumerConns[i].LocalAddr().(*net.UDPAddr).Port)
		assert.Equal(t, providerPorts[i], consumerConns[i].RemoteAddr().(*net.UDPAddr).Port, "consumer must talk to the address the provider connected from")
		assert.Equal(t, consumerPorts[i], providerConns[i].RemoteAddr().(*net.UDPAddr).Port)

		assertUDPConnsTalk(t, consumerConns[i], providerConns[i])
	}
}

func TestReverseConnect_ProviderKeepsHelloingUntilConsumerListens(t *testing.T) {
	keys := newReverseTestKeys(t)
	consumerPorts := acquireTestPorts(t, 2)
	providerPorts := acquireTestPorts(t, 2)

	// The first hellos are refused, which the provider must survive.
	provider := connectProviderAsync(keys, consumerPorts, providerPorts)
	time.Sleep(5 * reverseHelloInterval)

	listeners, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)
	awaitReverseConnect(t, listeners, keys, provider)
}

func TestReverseConnect_ConsumerIgnoresHellosNotFromProvider(t *testing.T) {
	keys := newReverseTestKeys(t)
	consumerPorts := acquireTestPorts(t, 2)
	providerPorts := acquireTestPorts(t, 2)

	listeners, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)

	// Someone who knows the consumer's ports but not the p2p keys sends hellos first.
	_, strangerPriv, err := GenerateKey()
	require.NoError(t, err)
	stranger, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	defer stranger.Close()
	for i, p := range consumerPorts {
		forged, err := sealReverseMsg(reverseHelloPrefix, i, strangerPriv, keys.consumerPub)
		require.NoError(t, err)
		_, err = stranger.WriteToUDP(forged, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: p})
		require.NoError(t, err)
		// A hello of the wrong connection is not accepted either.
		wrongIndex, err := sealReverseMsg(reverseHelloPrefix, 1-i, keys.providerPriv, keys.consumerPub)
		require.NoError(t, err)
		_, err = stranger.WriteToUDP(wrongIndex, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: p})
		require.NoError(t, err)
	}
	time.Sleep(reverseHelloInterval)

	provider := connectProviderAsync(keys, consumerPorts, providerPorts)
	consumerConns, _ := awaitReverseConnect(t, listeners, keys, provider)

	for i := range consumerConns {
		assert.Equal(t, providerPorts[i], consumerConns[i].RemoteAddr().(*net.UDPAddr).Port)
	}
}

func TestReverseConnect_ConsumerGivesUpWithoutProvider(t *testing.T) {
	keys := newReverseTestKeys(t)
	consumerPorts := acquireTestPorts(t, 2)

	listeners, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = acceptReverseConnect(ctx, listeners, keys.consumerPriv, keys.providerPub)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// The ports are free again.
	again, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)
	closeUDPConns(again)
}

func TestReverseConnect_ProviderGivesUpWithoutAck(t *testing.T) {
	keys := newReverseTestKeys(t)
	consumerPorts := acquireTestPorts(t, 2)
	providerPorts := acquireTestPorts(t, 2)

	// The consumer receives the hellos, but never acknowledges them.
	silent, err := listenReverseConnect("127.0.0.1", consumerPorts)
	require.NoError(t, err)
	defer closeUDPConns(silent)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = reverseConnectToConsumer(ctx, "127.0.0.1", consumerPorts, providerPorts, keys.providerPriv, keys.consumerPub)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestReverseMessages(t *testing.T) {
	keys := newReverseTestKeys(t)

	hello, err := sealReverseMsg(reverseHelloPrefix, 1, keys.providerPriv, keys.consumerPub)
	require.NoError(t, err)

	assert.True(t, openReverseMsg(hello, reverseHelloPrefix, 1, keys.consumerPriv, keys.providerPub))
	assert.False(t, openReverseMsg(hello, reverseHelloPrefix, 0, keys.consumerPriv, keys.providerPub), "other connection")
	assert.False(t, openReverseMsg(hello, reverseAckPrefix, 1, keys.consumerPriv, keys.providerPub), "other message kind")

	// A hello sent back to the provider in place of an ack is not an ack.
	asAck := append(append([]byte{}, reverseAckPrefix...), hello[len(reverseHelloPrefix):]...)
	assert.False(t, openReverseMsg(asAck, reverseAckPrefix, 1, keys.providerPriv, keys.consumerPub))

	for _, msg := range [][]byte{nil, reverseHelloPrefix, append(append([]byte{}, reverseHelloPrefix...), 1, 2, 3)} {
		assert.False(t, openReverseMsg(msg, reverseHelloPrefix, 1, keys.consumerPriv, keys.providerPub))
	}
}

func TestReverseConnectRequested(t *testing.T) {
	setTestP2PConfig(t, false)
	assert.False(t, reverseConnectRequested("scraping"), "the consumer did not enable it")

	setTestP2PConfig(t, true)
	for _, serviceType := range []string{"wireguard", "scraping", "data_transfer", "dvpn"} {
		assert.True(t, reverseConnectRequested(serviceType), serviceType)
	}
	for _, serviceType := range []string{"openvpn", "quic_scraping"} {
		assert.False(t, reverseConnectRequested(serviceType), serviceType)
	}
}

func TestIsReverseConnected(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	defer conn.Close()

	assert.False(t, IsReverseConnected(conn))
	assert.True(t, IsReverseConnected(reverseServiceConn{conn}))
}

func TestPeerPacketCheck(t *testing.T) {
	keys := newReverseTestKeys(t)

	sink, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	defer sink.Close()
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)

	block, err := newBlockCrypt(keys.providerPriv, keys.consumerPub)
	require.NoError(t, err)
	sess, err := kcp.NewConn3(1, sink.LocalAddr(), block, 10, 3, sender)
	require.NoError(t, err)
	defer sess.Close()
	_, err = sess.Write([]byte("a p2p message"))
	require.NoError(t, err)

	buf := make([]byte, mtuLimit)
	require.NoError(t, sink.SetReadDeadline(time.Now().Add(2*time.Second)))
	n, err := sink.Read(buf)
	require.NoError(t, err)
	packet := buf[:n]

	fromPeer, err := newPeerPacketCheck(keys.consumerPriv, keys.providerPub)
	require.NoError(t, err)
	assert.True(t, fromPeer(packet), "a packet of the peer's KCP session")

	_, otherPriv, err := GenerateKey()
	require.NoError(t, err)
	fromOther, err := newPeerPacketCheck(otherPriv, keys.providerPub)
	require.NoError(t, err)
	assert.False(t, fromOther(packet), "a packet encrypted with another key")

	random := make([]byte, n)
	_, err = rand.Read(random)
	require.NoError(t, err)
	assert.False(t, fromPeer(random))
	assert.False(t, fromPeer(packet[:kcpNonceSize]))
}

// TestChannel_FollowsPeerToNewIP moves the provider behind a fake NAT to a new IP, as
// when its NAT or ISP changes the address, and checks that only a channel that follows
// its peer keeps working.
func TestChannel_FollowsPeerToNewIP(t *testing.T) {
	newIP := nonLoopbackIPv4(t)

	for _, follow := range []bool{true, false} {
		follow := follow
		name := "channel that follows its peer"
		if !follow {
			name = "channel that does not follow its peer"
		}

		t.Run(name, func(t *testing.T) {
			routes := useTestRouter(t)
			keys := newReverseTestKeys(t)
			consumerPort := acquireTestPorts(t, 1)[0]

			nat := newTestNAT(t, newIP, consumerPort)

			providerConn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")}, nat.inside())
			require.NoError(t, err)
			nat.start(providerConn.LocalAddr().(*net.UDPAddr))
			provider, err := newChannel(providerConn, keys.providerPriv, keys.consumerPub, 1)
			require.NoError(t, err)
			defer provider.Close()

			consumerConn := &testServiceConn{
				local:  &net.UDPAddr{IP: net.IPv4zero, Port: consumerPort},
				remote: nat.outside(),
			}
			consumer, err := newChannel(consumerConn, keys.consumerPriv, keys.providerPub, 1)
			require.NoError(t, err)
			if follow {
				require.NoError(t, consumer.followPeer())
			}

			for _, ch := range []*channel{provider, consumer} {
				ch.Handle("ping", func(c Context) error { return c.OK() })
				require.NoError(t, ch.launchReadSendLoops())
			}

			requireSend(t, consumer, nil)
			requireSend(t, provider, nil)

			nat.moveToNewIP()

			// The provider reaches the consumer from its new address. The consumer can
			// answer it only if it follows the provider there.
			if follow {
				requireSend(t, provider, nil)
				requireSend(t, consumer, nil)
				assert.Equal(t, 1, routes.count(newIP), "the new address must be routed around the tunnel")
			} else {
				requireSend(t, provider, ErrSendTimeout)
				requireSend(t, consumer, ErrSendTimeout)
			}

			require.NoError(t, consumer.Close())
			assert.Zero(t, routes.count(newIP))
		})
	}
}

type reverseConnectResult struct {
	conns []*net.UDPConn
	err   error
}

func connectProviderAsync(keys reverseTestKeys, consumerPorts, providerPorts []int) <-chan reverseConnectResult {
	result := make(chan reverseConnectResult, 1)
	go func() {
		conns, err := reverseConnectToConsumer(context.Background(), "127.0.0.1", consumerPorts, providerPorts, keys.providerPriv, keys.consumerPub)
		result <- reverseConnectResult{conns: conns, err: err}
	}()
	return result
}

// awaitReverseConnect accepts the provider's connection on the listeners and returns
// the consumer's and the provider's connections, failing as soon as either side fails.
func awaitReverseConnect(t *testing.T, listeners []*net.UDPConn, keys reverseTestKeys, provider <-chan reverseConnectResult) (consumerConns, providerConns []*net.UDPConn) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	consumer := make(chan reverseConnectResult, 1)
	go func() {
		conns, err := acceptReverseConnect(ctx, listeners, keys.consumerPriv, keys.providerPub)
		consumer <- reverseConnectResult{conns: conns, err: err}
	}()

	var c, p reverseConnectResult
	for received := 0; received < 2; received++ {
		select {
		case c = <-consumer:
			require.NoError(t, c.err, "consumer")
			t.Cleanup(func() { closeUDPConns(c.conns) })
		case p = <-provider:
			require.NoError(t, p.err, "provider")
			t.Cleanup(func() { closeUDPConns(p.conns) })
		}
	}
	return c.conns, p.conns
}

// acquireTestPorts returns free ports below the ephemeral port ranges of the operating
// systems, so that sockets bound by the system meanwhile cannot take them.
func acquireTestPorts(t *testing.T, n int) []int {
	t.Helper()

	ports, err := port.NewFixedRangePool(port.Range{Start: 10000, End: 30000}).AcquireMultiple(n)
	require.NoError(t, err)

	res := make([]int, 0, n)
	for _, p := range ports {
		res = append(res, p.Num())
	}
	return res
}

func assertUDPConnsTalk(t *testing.T, a, b *net.UDPConn) {
	t.Helper()

	buf := make([]byte, 64)
	for _, pair := range [][2]*net.UDPConn{{a, b}, {b, a}} {
		from, to := pair[0], pair[1]
		_, err := from.Write([]byte("data"))
		require.NoError(t, err)

		require.NoError(t, to.SetReadDeadline(time.Now().Add(time.Second)))
		for {
			n, err := to.Read(buf)
			require.NoError(t, err)
			if string(buf[:n]) == "data" { // Skip repeated reverse connect messages.
				break
			}
		}
	}
}

func requireSend(t *testing.T, ch *channel, wantErr error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := ch.Send(ctx, "ping", &Message{Data: []byte("ping")})
	if wantErr == nil {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, wantErr)
	}
}

func nonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()

	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && !ipNet.IP.IsLoopback() && ipNet.IP.To4() != nil {
			return ipNet.IP.To4()
		}
	}

	t.Skip("no non-loopback IPv4 address to move the peer to")
	return nil
}

// testNAT forwards a provider's UDP packets to a consumer from an outside address,
// and the consumer's packets sent to that address back to the provider. moveToNewIP
// switches to a new outside address on another IP and drops packets sent to the old one.
type testNAT struct {
	insideConn       *net.UDPConn
	oldConn, newConn *net.UDPConn
	consumerPort     int
	newIP            net.IP
	moved            atomic.Bool
	provider         *net.UDPAddr
}

func newTestNAT(t *testing.T, newIP net.IP, consumerPort int) *testNAT {
	t.Helper()

	listen := func(ip net.IP) *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		require.NoError(t, err)
		t.Cleanup(func() { c.Close() })
		return c
	}

	return &testNAT{
		insideConn:   listen(net.ParseIP("127.0.0.1")),
		oldConn:      listen(net.ParseIP("127.0.0.1")),
		newConn:      listen(newIP),
		consumerPort: consumerPort,
		newIP:        newIP,
	}
}

// start starts forwarding for the provider at the given address.
func (n *testNAT) start(provider *net.UDPAddr) {
	n.provider = provider
	go n.forwardToConsumer()
	go n.forwardToProvider(n.oldConn, false)
	go n.forwardToProvider(n.newConn, true)
}

func (n *testNAT) inside() *net.UDPAddr  { return n.insideConn.LocalAddr().(*net.UDPAddr) }
func (n *testNAT) outside() *net.UDPAddr { return n.oldConn.LocalAddr().(*net.UDPAddr) }
func (n *testNAT) moveToNewIP()          { n.moved.Store(true) }

func (n *testNAT) forwardToConsumer() {
	buf := make([]byte, mtuLimit)
	for {
		size, err := n.insideConn.Read(buf)
		if err != nil {
			return
		}

		if n.moved.Load() {
			n.newConn.WriteToUDP(buf[:size], &net.UDPAddr{IP: n.newIP, Port: n.consumerPort})
		} else {
			n.oldConn.WriteToUDP(buf[:size], &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: n.consumerPort})
		}
	}
}

func (n *testNAT) forwardToProvider(conn *net.UDPConn, isNew bool) {
	buf := make([]byte, mtuLimit)
	for {
		size, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n.moved.Load() != isNew {
			continue // The mapping is gone.
		}

		n.insideConn.WriteToUDP(buf[:size], n.provider)
	}
}

type testServiceConn struct {
	local, remote *net.UDPAddr
}

func (c *testServiceConn) Close() error         { return nil }
func (c *testServiceConn) LocalAddr() net.Addr  { return c.local }
func (c *testServiceConn) RemoteAddr() net.Addr { return c.remote }

// testRouter counts route exclusions instead of changing routes.
type testRouter struct {
	mu       sync.Mutex
	excluded map[string]int
}

func useTestRouter(t *testing.T) *testRouter {
	t.Helper()

	r := &testRouter{excluded: map[string]int{}}
	previous := router.DefaultRouter
	router.DefaultRouter = r
	t.Cleanup(func() { router.DefaultRouter = previous })
	return r
}

func (r *testRouter) ExcludeIP(ip net.IP) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.excluded[ip.String()]++
	return nil
}

func (r *testRouter) RemoveExcludedIP(ip net.IP) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.excluded[ip.String()] > 0 {
		r.excluded[ip.String()]--
	}
	return nil
}

func (r *testRouter) Clean() error { return nil }

func (r *testRouter) count(ip net.IP) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.excluded[ip.String()]
}
