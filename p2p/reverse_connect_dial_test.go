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
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nats_lib "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/mysteriumnetwork/node/communication/nats"
	node_config "github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/ip"
	"github.com/mysteriumnetwork/node/core/port"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/pb"
	"github.com/mysteriumnetwork/node/trace"
)

// TestDial_ReverseConnect connects a consumer and a provider through Dial and Listen,
// with and without reverse connect on each side, and checks that the channel works and
// that reverse connect is used only when both sides support it.
func TestDial_ReverseConnect(t *testing.T) {
	const reportedIP = "1.2.3.4"
	tests := []struct {
		name          string
		consumerAsks  bool
		providerIsOld bool
		wantReverse   bool
		// wantExcluded is the provider IP the consumer routes around its tunnels: the
		// reported one, or the one the provider connected from with reverse connect.
		wantExcluded string
	}{
		{name: "consumer asks, provider supports it", consumerAsks: true, wantReverse: true, wantExcluded: "127.0.0.1"},
		{name: "consumer asks, provider does not know it", consumerAsks: true, providerIsOld: true, wantExcluded: reportedIP},
		{name: "consumer does not ask", wantExcluded: reportedIP},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			setTestP2PConfig(t, tt.consumerAsks)
			routes := useTestRouter(t)

			broker := newTestBroker()
			defer broker.stop()
			if tt.providerIsOld {
				// A provider that does not know the field ignores it, as if it were not there.
				broker.rewrite = forgetReverseConnectRequest
			}

			consumerID := identity.FromAddress("0x1111111111111111111111111111111111111111")
			providerID := identity.FromAddress("0x2222222222222222222222222222222222222222")
			resolver := ip.NewResolverMock(reportedIP)

			providerChannels := make(chan Channel, 1)
			listener := NewListener(broker, testSignerFactory, testVerifier{}, resolver, eventbus.New())
			stopListening, err := listener.Listen(providerID, "scraping", func(ch Channel) {
				ch.Handle("ping", func(c Context) error { return c.OK() })
				providerChannels <- ch
			})
			require.NoError(t, err)
			defer stopListening()

			dialer := NewDialer(broker, testSignerFactory, testVerifierFactory, resolver, port.NewFixedRangePool(port.Range{Start: 10000, End: 30000}), eventbus.New())
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			consumer, err := dialer.Dial(ctx, consumerID, providerID, "scraping", ContactDefinition{BrokerAddresses: broker.Servers()}, trace.NewTracer("test"))
			require.NoError(t, err)
			consumer.Handle("ping", func(c Context) error { return c.OK() })

			var provider Channel
			select {
			case provider = <-providerChannels:
			case <-time.After(5 * time.Second):
				t.Fatal("provider did not get a channel")
			}
			defer provider.Close()

			for _, ch := range []Channel{consumer, provider} {
				sendCtx, sendCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, err := ch.Send(sendCtx, "ping", &Message{Data: []byte("ping")})
				sendCancel()
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantReverse, IsReverseConnected(provider.ServiceConn()), "provider service conn")
			assert.Equal(t, tt.wantReverse, consumer.(*channel).isPeerPacket != nil, "consumer follows the provider")
			assert.Equal(t, 1, routes.count(net.ParseIP(tt.wantExcluded)), "excluded %s", tt.wantExcluded)
			if tt.wantReverse {
				assert.Zero(t, routes.count(net.ParseIP(reportedIP)), "reverse connect must not route the reported IP")
			}

			// The consumer's service conn goes to the provider's service port.
			assert.Equal(t,
				provider.ServiceConn().LocalAddr().(*net.UDPAddr).Port,
				consumer.ServiceConn().RemoteAddr().(*net.UDPAddr).Port,
			)

			require.NoError(t, consumer.Close())
			if tt.wantReverse {
				assert.Zero(t, routes.count(net.ParseIP(tt.wantExcluded)), "closing the channel removes the exclusions reverse connect added")
			}
		})
	}
}

func setTestP2PConfig(t *testing.T, reverseConnect bool) {
	t.Helper()

	settings := map[string]interface{}{
		node_config.FlagReverseConnect.Name: reverseConnect,
		node_config.FlagSTUNservers.Name:    []string{},
		// Other methods need the internet.
		node_config.FlagTraversal.Name: "holepunching",
		// Below the ephemeral port ranges, so that sockets bound by the system cannot
		// take the ports between their checks and use.
		node_config.FlagUDPListenPorts.Name: "10000:30000",
	}
	for key, value := range settings {
		node_config.Current.SetUser(key, value)
	}
	t.Cleanup(func() {
		for key := range settings {
			node_config.Current.RemoveUser(key)
		}
	})
}

// forgetReverseConnectRequest removes the consumer's reverse connect request from its
// first config exchange message, and signs the message again.
func forgetReverseConnectRequest(subject string, data []byte) []byte {
	if !strings.HasSuffix(subject, ".p2p-config-exchange") {
		return data
	}

	var signed pb.P2PSignedMsg
	if err := proto.Unmarshal(data, &signed); err != nil {
		return data
	}
	var msg pb.P2PConfigExchangeMsg
	if err := proto.Unmarshal(signed.Data, &msg); err != nil {
		return data
	}
	signer, ok := testSignerOf(signed.Signature)
	if !ok {
		return data
	}

	msg.ReverseConnect = false
	repacked, err := packSignedMsg(testSignerFactory, signer, &msg)
	if err != nil {
		return data
	}
	return repacked
}

// testBroker delivers messages between a consumer and a provider in the same process,
// with the subjects signed by the provider unsigned as the NATS proxy does. Like NATS,
// it hands the messages of a subscription to its handler one at a time.
type testBroker struct {
	mu      sync.Mutex
	subs    map[string][]chan *nats_lib.Msg
	inboxes atomic.Int64
	done    chan struct{}
	// rewrite, when set, changes messages before delivery.
	rewrite func(subject string, data []byte) []byte
}

func newTestBroker() *testBroker {
	return &testBroker{subs: map[string][]chan *nats_lib.Msg{}, done: make(chan struct{})}
}

func (b *testBroker) stop() { close(b.done) }

func (b *testBroker) Connect(...*url.URL) (nats.Connection, error) { return b, nil }

func (b *testBroker) Open() error       { return nil }
func (b *testBroker) Close()            {}
func (b *testBroker) Servers() []string { return []string{"nats://127.0.0.1:4222"} }

func (b *testBroker) Publish(subject string, payload []byte) error {
	b.deliver(&nats_lib.Msg{Subject: unsignSubject(subject), Data: payload})
	return nil
}

func (b *testBroker) Subscribe(subject string, handler nats_lib.MsgHandler) (*nats_lib.Subscription, error) {
	msgs := make(chan *nats_lib.Msg, 64)
	go func() {
		for {
			select {
			case msg := <-msgs:
				handler(msg)
			case <-b.done:
				return
			}
		}
	}()

	b.mu.Lock()
	defer b.mu.Unlock()
	subject = unsignSubject(subject)
	b.subs[subject] = append(b.subs[subject], msgs)
	return &nats_lib.Subscription{}, nil
}

func (b *testBroker) Request(subject string, payload []byte, timeout time.Duration) (*nats_lib.Msg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return b.RequestWithContext(ctx, subject, payload)
}

func (b *testBroker) RequestWithContext(ctx context.Context, subject string, payload []byte) (*nats_lib.Msg, error) {
	inbox := fmt.Sprintf("_INBOX.%d", b.inboxes.Add(1))
	replies := make(chan *nats_lib.Msg, 1)
	if _, err := b.Subscribe(inbox, func(msg *nats_lib.Msg) {
		select {
		case replies <- msg:
		default:
		}
	}); err != nil {
		return nil, err
	}

	b.deliver(&nats_lib.Msg{Subject: unsignSubject(subject), Reply: inbox, Data: payload})

	select {
	case reply := <-replies:
		return reply, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *testBroker) deliver(msg *nats_lib.Msg) {
	if b.rewrite != nil {
		msg.Data = b.rewrite(msg.Subject, msg.Data)
	}

	b.mu.Lock()
	subs := append([]chan *nats_lib.Msg{}, b.subs[msg.Subject]...)
	b.mu.Unlock()

	for _, sub := range subs {
		select {
		case sub <- msg:
		case <-b.done:
		}
	}
}

// unsignSubject turns "signed.<signature>.<timestamp>.<subject>" into "<subject>".
func unsignSubject(subject string) string {
	if parts := strings.SplitN(subject, ".", 4); len(parts) == 4 && parts[0] == "signed" {
		return parts[3]
	}
	return subject
}

// testSigner "signs" a message by prefixing it with the signer's address.
type testSigner struct {
	id identity.Identity
}

func testSignerFactory(id identity.Identity) identity.Signer {
	return testSigner{id: id}
}

func (s testSigner) Sign(message []byte) (identity.Signature, error) {
	return identity.SignatureBytes(append([]byte(s.id.Address+"|"), message...)), nil
}

func testSignerOf(signature []byte) (identity.Identity, bool) {
	i := bytes.IndexByte(signature, '|')
	if i < 0 {
		return identity.Identity{}, false
	}
	return identity.FromAddress(string(signature[:i])), true
}

// testVerifier accepts messages signed by testSigner, by the expected identity if set.
type testVerifier struct {
	expected *identity.Identity
}

func testVerifierFactory(id identity.Identity) identity.Verifier {
	return testVerifier{expected: &id}
}

func (v testVerifier) Verify(message []byte, signature identity.Signature) (bool, identity.Identity) {
	sig := signature.Bytes()
	signer, ok := testSignerOf(sig)
	if !ok || !bytes.Equal(sig[len(signer.Address)+1:], message) {
		return false, identity.Identity{}
	}
	if v.expected != nil && v.expected.Address != signer.Address {
		return false, signer
	}
	return true, signer
}
