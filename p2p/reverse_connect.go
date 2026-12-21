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

// Reverse connect lets a provider connect to a consumer that accepts inbound UDP on
// its public IP, such as a consumer running on a server, instead of NAT hole punching.
//
// The consumer asks for it in its first config exchange message and the provider agrees
// in its reply. The provider then needs no port mapping, reachability check or STUN: it
// takes two local ports and, once the consumer acknowledges the config exchange, sends an
// authenticated hello from each of them to the matching consumer port until the consumer
// acknowledges it. The hellos open the provider's NAT for the consumer's replies, whatever
// the NAT type, and tell the consumer the address the NAT gave the provider. The p2p
// channel and the service then use these connections as they use punched ones.
//
// The consumer's address stays the same for the whole session, so the provider can keep
// its connections alive, and the consumer can follow the provider to a new address after
// the provider's NAT or IP changes. See IsReverseConnected and channel.followPeer.
//
// Peers that do not support it ignore the request and connect as before.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/nacl/box"

	node_config "github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/router"
)

const (
	// reverseConnectTimeout bounds how long both peers wait for each other's reverse
	// connect messages. It matches the NAT pinger's timeout.
	reverseConnectTimeout = 10 * time.Second
	// reverseHelloInterval is how long the provider waits for the consumer to acknowledge
	// its first hello before it repeats it. It doubles with every repeat, up to
	// reverseHelloMaxInterval: a consumer that listens answers the first hello, and a
	// consumer that gives someone else's address gets only a few hellos sent there.
	reverseHelloInterval    = 50 * time.Millisecond
	reverseHelloMaxInterval = time.Second
	// reverseAckRepeats is the number of extra acknowledgements the consumer sends from
	// each connection it hands over, in case the provider missed the earlier ones.
	reverseAckRepeats = 4
	// reverseAckRepeatInterval is the delay between repeated acknowledgements.
	reverseAckRepeatInterval = 20 * time.Millisecond
	// reverseMsgMaxLen is larger than any reverse connect message.
	reverseMsgMaxLen = 256

	// kcpNonceSize and kcpCRCSize describe the header kcp-go puts in front of every
	// encrypted packet: a nonce, then a CRC32 of the rest of the packet, all encrypted.
	kcpNonceSize = 16
	kcpCRCSize   = 4
)

var (
	reverseHelloPrefix = []byte("myst-reverse-hello:")
	reverseAckPrefix   = []byte("myst-reverse-ack:")
)

// reverseConnectSupported reports whether reverse connect may replace NAT hole punching
// for the service. QUIC services are connected by the provider anyway, and OpenVPN keeps
// hole punching, as reverse connect was built for the WireGuard based services.
func reverseConnectSupported(serviceType string) bool {
	return serviceType != "openvpn" && serviceType != "quic_scraping"
}

// reverseConnectRequested reports whether the consumer asks providers of the service to
// connect to it.
func reverseConnectRequested(serviceType string) bool {
	return node_config.GetBool(node_config.FlagReverseConnect) && reverseConnectSupported(serviceType)
}

// reverseServiceConn is the service connection of a channel that the provider opened
// to a consumer which accepts inbound UDP.
type reverseServiceConn struct {
	*net.UDPConn
}

// ReverseConnected marks the connection for IsReverseConnected.
func (reverseServiceConn) ReverseConnected() bool {
	return true
}

// IsReverseConnected reports whether the provider opened the service connection itself
// to a consumer that accepts inbound UDP, instead of NAT hole punching. The consumer's
// address does not change then, so the provider's keepalives reach it after the
// provider's own address changes.
func IsReverseConnected(conn ServiceConn) bool {
	rc, ok := conn.(interface{ ReverseConnected() bool })
	return ok && rc.ReverseConnected()
}

// reverseConnectToConsumer opens the provider's connections to a consumer that accepts
// inbound UDP: from each local port to the matching consumer port, it sends a hello
// until the consumer acknowledges it.
func reverseConnectToConsumer(ctx context.Context, consumerIP string, consumerPorts, localPorts []int, privateKey PrivateKey, peerPubKey PublicKey) ([]*net.UDPConn, error) {
	if len(consumerPorts) != requiredConnCount || len(localPorts) != requiredConnCount {
		return nil, fmt.Errorf("reverse connect needs %d local and consumer ports, got %d and %d", requiredConnCount, len(localPorts), len(consumerPorts))
	}

	ip := net.ParseIP(consumerIP)
	if ip == nil {
		return nil, fmt.Errorf("invalid consumer IP %q", consumerIP)
	}

	ctx, cancel := context.WithTimeout(ctx, reverseConnectTimeout)
	defer cancel()

	conns := make([]*net.UDPConn, 0, requiredConnCount)
	for i := range localPorts {
		conn, err := net.DialUDP("udp4", &net.UDPAddr{Port: localPorts[i]}, &net.UDPAddr{IP: ip, Port: consumerPorts[i]})
		if err == nil {
			err = router.ProtectUDPConn(conn)
			if err != nil {
				conn.Close()
			}
		}
		if err != nil {
			closeUDPConns(conns)
			return nil, fmt.Errorf("could not create UDP conn to consumer: %w", err)
		}
		conns = append(conns, conn)
	}

	errs := make(chan error, len(conns))
	for i, conn := range conns {
		go func(i int, conn *net.UDPConn) {
			errs <- helloUntilAck(ctx, conn, i, privateKey, peerPubKey)
		}(i, conn)
	}

	var firstErr error
	for range conns {
		if err := <-errs; err != nil && firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	if firstErr != nil {
		closeUDPConns(conns)
		return nil, fmt.Errorf("consumer did not acknowledge reverse connect: %w", firstErr)
	}

	return conns, nil
}

// helloUntilAck sends the provider's hello for connection index until the consumer
// acknowledges it.
func helloUntilAck(ctx context.Context, conn *net.UDPConn, index int, privateKey PrivateKey, peerPubKey PublicKey) error {
	hello, err := sealReverseMsg(reverseHelloPrefix, index, privateKey, peerPubKey)
	if err != nil {
		return err
	}

	buf := make([]byte, reverseMsgMaxLen)
	interval := reverseHelloInterval
	for {
		if _, err := conn.Write(hello); err != nil {
			// The consumer refuses hellos until it listens, and the kernel reports the
			// refusal on a later call. The next hello is sent anyway.
			log.Trace().Err(err).Msg("Failed to send reverse connect hello")
		}

		resendAt := time.Now().Add(interval)
		if err := conn.SetReadDeadline(resendAt); err != nil {
			return err
		}
		interval = min(2*interval, reverseHelloMaxInterval)

		if acked := awaitReverseAck(ctx, conn, buf, index, privateKey, peerPubKey, resendAt); acked {
			return conn.SetReadDeadline(time.Time{})
		}

		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// awaitReverseAck reads from conn until the consumer acknowledges connection index or
// the hello is due again.
func awaitReverseAck(ctx context.Context, conn *net.UDPConn, buf []byte, index int, privateKey PrivateKey, peerPubKey PublicKey, resendAt time.Time) bool {
	for {
		n, err := conn.Read(buf)
		if err == nil {
			if openReverseMsg(buf[:n], reverseAckPrefix, index, privateKey, peerPubKey) {
				return true
			}
			continue
		}

		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return false
		}

		// A refusal reported for an earlier hello: wait until the hello is due again.
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(resendAt)):
		}
		return false
	}
}

// listenReverseConnect binds the consumer's ports before it acknowledges the config
// exchange, so that the provider's first hellos are not refused.
func listenReverseConnect(localIP string, ports []int) ([]*net.UDPConn, error) {
	listeners := make([]*net.UDPConn, 0, len(ports))
	for _, p := range ports {
		l, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(localIP), Port: p})
		if err == nil {
			err = router.ProtectUDPConn(l)
			if err != nil {
				l.Close()
			}
		}
		if err != nil {
			closeUDPConns(listeners)
			return nil, fmt.Errorf("could not listen for reverse connect on port %d: %w", p, err)
		}
		listeners = append(listeners, l)
	}

	return listeners, nil
}

// acceptReverseConnect waits for the provider's hello on every listener and acknowledges
// it. It returns connections from the listeners' ports to the addresses the hellos came
// from, the addresses the provider's NAT gave it, and closes the listeners.
func acceptReverseConnect(ctx context.Context, listeners []*net.UDPConn, privateKey PrivateKey, peerPubKey PublicKey) ([]*net.UDPConn, error) {
	acks := make([][]byte, len(listeners))
	for i := range listeners {
		ack, err := sealReverseMsg(reverseAckPrefix, i, privateKey, peerPubKey)
		if err != nil {
			closeUDPConns(listeners)
			return nil, err
		}
		acks[i] = ack
	}

	ctx, cancel := context.WithTimeout(ctx, reverseConnectTimeout)
	defer cancel()

	hellos := make(chan reverseHello, len(listeners))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i, l := range listeners {
		wg.Add(1)
		go func(i int, l *net.UDPConn) {
			defer wg.Done()
			answerHellos(stop, l, i, acks[i], privateKey, peerPubKey, hellos)
		}(i, l)
	}

	peers := make([]*net.UDPAddr, len(listeners))
	for received := 0; received < len(listeners); received++ {
		select {
		case h := <-hellos:
			peers[h.index] = h.from
		case <-ctx.Done():
			close(stop)
			wg.Wait()
			ports := make([]int, 0, len(listeners))
			for _, l := range listeners {
				ports = append(ports, l.LocalAddr().(*net.UDPAddr).Port)
			}
			closeUDPConns(listeners)
			return nil, fmt.Errorf("no reverse connect hello from provider on UDP ports %v, check that they accept inbound traffic: %w", ports, ctx.Err())
		}
	}
	close(stop)
	wg.Wait()

	conns := make([]*net.UDPConn, 0, len(listeners))
	for i, l := range listeners {
		laddr := l.LocalAddr().(*net.UDPAddr)
		l.Close()

		conn, err := net.DialUDP("udp4", laddr, peers[i])
		if err == nil {
			err = router.ProtectUDPConn(conn)
			if err != nil {
				conn.Close()
			}
		}
		if err != nil {
			closeUDPConns(conns)
			closeUDPConns(listeners[i+1:])
			return nil, fmt.Errorf("could not create UDP conn to provider: %w", err)
		}

		log.Debug().Msgf("Provider connected from %s to local port %d", peers[i], laddr.Port)
		go repeatReverseAck(conn, acks[i])
		conns = append(conns, conn)
	}

	return conns, nil
}

type reverseHello struct {
	index int
	from  *net.UDPAddr
}

// answerHellos acknowledges every provider hello for connection index that reaches the
// listener, and reports where the first one came from, until stop is closed.
func answerHellos(stop <-chan struct{}, l *net.UDPConn, index int, ack []byte, privateKey PrivateKey, peerPubKey PublicKey, hellos chan<- reverseHello) {
	buf := make([]byte, reverseMsgMaxLen)
	reported := false
	for {
		select {
		case <-stop:
			return
		default:
		}

		if err := l.SetReadDeadline(time.Now().Add(reverseHelloInterval)); err != nil {
			log.Warn().Err(err).Msg("Failed to set reverse connect read deadline")
			return
		}

		n, from, err := l.ReadFromUDP(buf)
		if err != nil {
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				log.Debug().Err(err).Msg("Failed to read reverse connect hello")
				time.Sleep(reverseHelloInterval)
			}
			continue
		}

		if !openReverseMsg(buf[:n], reverseHelloPrefix, index, privateKey, peerPubKey) {
			continue
		}

		if _, err := l.WriteToUDP(ack, from); err != nil {
			log.Debug().Err(err).Msg("Failed to acknowledge reverse connect hello")
		}

		if !reported {
			reported = true
			hellos <- reverseHello{index: index, from: from}
		}
	}
}

// repeatReverseAck repeats the acknowledgement in case the provider missed the one sent
// when its hello arrived. It stops once the connection is closed for the next user of
// the port: the p2p channel or the service, which drop these messages.
func repeatReverseAck(conn *net.UDPConn, ack []byte) {
	for i := 0; i < reverseAckRepeats; i++ {
		if _, err := conn.Write(ack); err != nil {
			return
		}
		time.Sleep(reverseAckRepeatInterval)
	}
}

// sealReverseMsg returns a reverse connect message for connection index: the message
// prefix, followed by the prefix and the index encrypted and authenticated with the
// peers' p2p keys, so that nobody else can make one.
func sealReverseMsg(prefix []byte, index int, privateKey PrivateKey, peerPubKey PublicKey) ([]byte, error) {
	sealed, err := privateKey.Encrypt(peerPubKey, reversePayload(prefix, index))
	if err != nil {
		return nil, fmt.Errorf("could not seal reverse connect message: %w", err)
	}

	return append(append([]byte{}, prefix...), sealed...), nil
}

// openReverseMsg reports whether msg is the peer's reverse connect message of the given
// kind for connection index.
func openReverseMsg(msg, prefix []byte, index int, privateKey PrivateKey, peerPubKey PublicKey) bool {
	if !bytes.HasPrefix(msg, prefix) {
		return false
	}

	sealed := msg[len(prefix):]
	if len(sealed) < 24+box.Overhead {
		return false
	}

	payload, err := privateKey.Decrypt(peerPubKey, sealed)
	if err != nil {
		return false
	}

	return bytes.Equal(payload, reversePayload(prefix, index))
}

func reversePayload(prefix []byte, index int) []byte {
	return append(append([]byte{}, prefix...), byte(index))
}

// newPeerPacketCheck returns a check that a p2p channel packet comes from the peer: it
// decrypts a copy of the packet as the channel's KCP session does and verifies the
// packet's checksum. Only the peers know the key, so a packet that passes was sent by
// the peer, or is a copy of one. The check reuses a buffer, so only one goroutine may
// call it.
func newPeerPacketCheck(privateKey PrivateKey, peerPubKey PublicKey) (func(packet []byte) bool, error) {
	block, err := newBlockCrypt(privateKey, peerPubKey)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, mtuLimit)
	return func(packet []byte) bool {
		if len(packet) < kcpNonceSize+kcpCRCSize || len(packet) > len(buf) {
			return false
		}

		data := buf[:len(packet)]
		block.Decrypt(data, packet)
		data = data[kcpNonceSize:]

		return crc32.ChecksumIEEE(data[kcpCRCSize:]) == binary.LittleEndian.Uint32(data)
	}, nil
}

// reversePeerIPs are the provider addresses that reverse connect excluded from the
// consumer's default routes.
type reversePeerIPs struct {
	channelIP, serviceIP net.IP
}

// excludeReversePeerIPs routes the provider addresses that reverse connect found around
// the consumer's tunnels, as the consumer does with the provider's reported IP otherwise.
func excludeReversePeerIPs(channelConn, serviceConn ServiceConn) (*reversePeerIPs, error) {
	ips := &reversePeerIPs{
		channelIP: channelConn.RemoteAddr().(*net.UDPAddr).IP,
		serviceIP: serviceConn.RemoteAddr().(*net.UDPAddr).IP,
	}

	if err := router.ExcludeIP(ips.channelIP); err != nil {
		return nil, fmt.Errorf("failed to exclude peer IP from default routes: %w", err)
	}

	if ips.serviceIP.Equal(ips.channelIP) {
		return ips, nil
	}

	if err := router.ExcludeIP(ips.serviceIP); err != nil {
		removeExcludedIP(ips.channelIP)
		return nil, fmt.Errorf("failed to exclude peer service IP from default routes: %w", err)
	}

	return ips, nil
}

// remove removes all the exclusions.
func (ips *reversePeerIPs) remove() {
	removeExcludedIP(ips.channelIP)
	ips.removeServiceIP()
}

// removeServiceIP removes the exclusion of the service connection's IP when it differs
// from the channel's, as closing the channel removes the exclusion of the channel's.
func (ips *reversePeerIPs) removeServiceIP() {
	if !ips.serviceIP.Equal(ips.channelIP) {
		removeExcludedIP(ips.serviceIP)
	}
}

func removeExcludedIP(ip net.IP) {
	if err := router.RemoveExcludedIP(ip); err != nil {
		log.Warn().Err(err).Msgf("Failed to remove excluded peer IP %s", ip)
	}
}

func closeUDPConns(conns []*net.UDPConn) {
	for _, c := range conns {
		c.Close()
	}
}
