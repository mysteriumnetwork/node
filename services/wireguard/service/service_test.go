/*
 * Copyright (C) 2018 The "MysteriumNetwork/node" Authors.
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
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/ip"
	"github.com/mysteriumnetwork/node/core/policy/localcopy"
	"github.com/mysteriumnetwork/node/core/service"
	"github.com/mysteriumnetwork/node/core/service/servicestate"
	"github.com/mysteriumnetwork/node/core/shaper"
	"github.com/mysteriumnetwork/node/dns"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/nat"
	"github.com/mysteriumnetwork/node/p2p"
	wg "github.com/mysteriumnetwork/node/services/wireguard"
	"github.com/mysteriumnetwork/node/services/wireguard/key"
	"github.com/mysteriumnetwork/node/services/wireguard/resources"
	"github.com/mysteriumnetwork/node/services/wireguard/wgcfg"
)

var (
	pubIP   = "127.0.0.1"
	outIP   = "127.0.0.1"
	country = "LT"
)

var connectionEndpointStub = &mockConnectionEndpoint{}

func Test_Manager_Stop(t *testing.T) {
	manager := newManagerStub(pubIP, outIP, country)

	service := service.NewInstance(
		identity.FromAddress("0x1"),
		"",
		nil,
		market.ServiceProposal{},
		servicestate.Running,
		nil,
		localcopy.NewRepository(),
		nil,
	)

	go func() {
		err := manager.Serve(service)
		assert.NoError(t, err)
	}()

	waitABit()
	err := manager.Stop()
	assert.NoError(t, err)
}

func Test_Manager_Stop_AfterServeFailed(t *testing.T) {
	dnsHandler, err := dns.ResolveViaSystem()
	require.NoError(t, err)
	// The services share one DNS proxy, which another service is already using.
	dnsProxy := dns.NewProxy("127.0.0.1", 0, dnsHandler)
	require.NoError(t, dnsProxy.Run())

	manager := newManagerStub(pubIP, outIP, country)
	manager.dnsProxy = dnsProxy
	manager.ipResolver = ip.NewResolverMockFailing(errors.New("no network"))
	require.Error(t, manager.Serve(&service.Instance{}))

	stopped := make(chan error, 1)
	go func() { stopped <- manager.Stop() }()
	select {
	case err := <-stopped:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop is blocked")
	}

	// Fails if the proxy was already shut down.
	assert.NoError(t, dnsProxy.Stop())
}

func Test_Manager_Stop_AfterDNSFailure(t *testing.T) {
	manager := newManagerStub(pubIP, outIP, country)
	manager.dnsProxy = dns.NewProxy("127.0.0.1", 65536, nil)
	require.Error(t, manager.Serve(&service.Instance{}))
	require.False(t, manager.dnsProxyUsed)
	require.NoError(t, manager.Stop())
}

func Test_Manager_Prepare(t *testing.T) {
	otherProgram, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	manager := newManagerStub(pubIP, outIP, country)
	manager.dnsProxy = dns.NewProxy("127.0.0.1", otherProgram.LocalAddr().(*net.UDPAddr).Port, nil)
	require.ErrorContains(t, manager.Prepare(&service.Instance{}), otherProgram.LocalAddr().String())

	require.NoError(t, otherProgram.Close())
	require.NoError(t, manager.Prepare(&service.Instance{}))
	_, err = net.ListenPacket("udp4", otherProgram.LocalAddr().String())
	require.Error(t, err, "the proxy should use the port")
	require.NoError(t, manager.Prepare(&service.Instance{}))
	served := make(chan error, 1)
	go func() { served <- manager.Serve(&service.Instance{}) }()
	require.NoError(t, manager.Stop())
	require.NoError(t, <-served)
	// Fails if the proxy was started more than once.
	require.Error(t, manager.dnsProxy.Stop())
}

func Test_Manager_Stop_BeforeServe(t *testing.T) {
	manager := newManagerStub(pubIP, outIP, country)
	require.NoError(t, manager.Stop())

	served := make(chan error, 1)
	go func() { served <- manager.Serve(&service.Instance{}) }()
	select {
	case err := <-served:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve is blocked")
	}

	// Fails if Serve left the proxy running.
	assert.Error(t, manager.dnsProxy.Stop())
}

func Test_Manager_StopDuringSessionSetup(t *testing.T) {
	manager, endpoint, conn, config := sessionFixture(t)
	manager.connEndpointFactory = func() (wg.ConnectionEndpoint, error) {
		// Stop after setup began but before the session has a cleanup callback.
		require.NoError(t, manager.Stop())
		return endpoint, nil
	}
	params, err := manager.ProvideConfig("session", config, conn)
	require.ErrorContains(t, err, "stopped during session setup")
	assert.Nil(t, params)
	assert.Equal(t, 1, endpoint.stops)
	assert.Empty(t, manager.sessionCleanup)
}

func Test_Manager_StopEndsActiveSession(t *testing.T) {
	manager, endpoint, conn, config := sessionFixture(t)
	params, err := manager.ProvideConfig("session", config, conn)
	require.NoError(t, err)

	require.NoError(t, manager.Stop())
	require.Equal(t, 1, endpoint.stops)
	params.SessionDestroyCallback()
	assert.Equal(t, 1, endpoint.stops)
}

func Test_Manager_ProvideConfigAfterStop(t *testing.T) {
	manager, _, conn, config := sessionFixture(t)
	require.NoError(t, manager.Stop())
	manager.connEndpointFactory = func() (wg.ConnectionEndpoint, error) {
		t.Fatal("stopped service tried to create a connection")
		return nil, nil
	}

	params, err := manager.ProvideConfig("session", config, conn)
	require.ErrorContains(t, err, "service is not running")
	assert.Nil(t, params)
}

func Test_Manager_Stop_Datarace(t *testing.T) {
	manager, endpoint, conn, config := sessionFixture(t)
	params, err := manager.ProvideConfig("session", config, conn)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Go(params.SessionDestroyCallback)
	require.NoError(t, manager.Stop())
	wg.Wait()
	require.NoError(t, manager.Stop())
	assert.Equal(t, 1, endpoint.stops)
	assert.Empty(t, manager.sessionCleanup)
}

func Test_Manager_ProviderConfig_FailsWhenSessionConfigIsInvalid(t *testing.T) {
	manager := newManagerStub(pubIP, outIP, country)

	params, err := manager.ProvideConfig("", nil, nil)

	assert.Nil(t, params)
	assert.Error(t, err)
}

func Test_Manager_ProvideConfig_KeepsReverseConnectedSessionsAlive(t *testing.T) {
	tests := []struct {
		name          string
		reverse       bool
		wantKeepAlive int
	}{
		{name: "hole punched or forwarded port", wantKeepAlive: 0},
		{name: "provider connected to the consumer", reverse: true, wantKeepAlive: reverseConnectKeepAlive},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager, endpoint, conn, sessionConfig := sessionFixture(t)
			var remoteConn p2p.ServiceConn = conn
			if tt.reverse {
				remoteConn = reverseConnectedConn{conn}
			}

			params, err := manager.ProvideConfig("session", sessionConfig, remoteConn)
			require.NoError(t, err)
			defer params.SessionDestroyCallback()

			peer := endpoint.providerConfig.Peer
			assert.Equal(t, tt.wantKeepAlive, peer.KeepAlivePeriodSeconds)
			// A peer endpoint would make WireGuard clients route all traffic to the consumer.
			assert.Nil(t, peer.Endpoint)
			assert.Equal(t, conn.LocalAddr().(*net.UDPAddr).Port, endpoint.providerConfig.ListenPort)
		})
	}
}

func sessionFixture(t *testing.T) (*Manager, *recordingConnectionEndpoint, *net.UDPConn, json.RawMessage) {
	t.Helper()
	endpoint := &recordingConnectionEndpoint{}
	manager := newManagerStub(pubIP, outIP, country)
	manager.connEndpointFactory = func() (wg.ConnectionEndpoint, error) { return endpoint, nil }
	manager.resourcesAllocator = resources.NewAllocator(nil, GetOptions().Subnet)
	manager.eventBus = eventbus.New()
	manager.sessionCleanup = map[string]func(){}
	manager.serviceInstance = service.NewInstance(identity.FromAddress("0x1"), "", nil, market.ServiceProposal{}, servicestate.Running, nil, localcopy.NewRepository(), nil)

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	privateKey, err := key.GeneratePrivateKey()
	require.NoError(t, err)
	publicKey, err := key.PrivateKeyToPublicKey(privateKey)
	require.NoError(t, err)
	sessionConfig, err := json.Marshal(wg.ConsumerConfig{PublicKey: publicKey})
	require.NoError(t, err)

	return manager, endpoint, conn, sessionConfig
}

type reverseConnectedConn struct {
	*net.UDPConn
}

func (reverseConnectedConn) ReverseConnected() bool { return true }

type recordingConnectionEndpoint struct {
	mockConnectionEndpoint
	providerConfig wgcfg.DeviceConfig
	stops          int
}

func (e *recordingConnectionEndpoint) Stop() error {
	e.stops++
	return nil
}

func (e *recordingConnectionEndpoint) StartProviderMode(_ string, config wgcfg.DeviceConfig) error {
	e.providerConfig = config
	return nil
}

func (e *recordingConnectionEndpoint) Config() (wg.ServiceConfig, error) {
	var config wg.ServiceConfig
	config.Consumer.IPAddress = e.providerConfig.Subnet
	return config, nil
}

// usually time.Sleep call gives a chance for other goroutines to kick in important when testing async code
func waitABit() {
	time.Sleep(10 * time.Millisecond)
}

type mockConnectionEndpoint struct{}

func (mce *mockConnectionEndpoint) StartConsumerMode(config wgcfg.DeviceConfig) error { return nil }
func (mce *mockConnectionEndpoint) ReconfigureConsumerMode(config wgcfg.DeviceConfig) error {
	return nil
}

func (mce *mockConnectionEndpoint) StartProviderMode(ip string, config wgcfg.DeviceConfig) error {
	return nil
}
func (mce *mockConnectionEndpoint) InterfaceName() string                { return "mce0" }
func (mce *mockConnectionEndpoint) Stop() error                          { return nil }
func (mce *mockConnectionEndpoint) Config() (wg.ServiceConfig, error)    { return wg.ServiceConfig{}, nil }
func (mce *mockConnectionEndpoint) AddPeer(_ string, _ wgcfg.Peer) error { return nil }
func (mce *mockConnectionEndpoint) RemovePeer(_ string) error            { return nil }
func (mce *mockConnectionEndpoint) ConfigureRoutes(_ net.IP) error       { return nil }
func (mce *mockConnectionEndpoint) PeerStats() (wgcfg.Stats, error) {
	return wgcfg.Stats{LastHandshake: time.Now()}, nil
}

func newManagerStub(pub, out, country string) *Manager {
	dnsHandler, _ := dns.ResolveViaSystem()

	return &Manager{
		done:       make(chan struct{}),
		ipResolver: ip.NewResolverMock("1.2.3.4"),
		natService: &serviceFake{},
		connEndpointFactory: func() (wg.ConnectionEndpoint, error) {
			return connectionEndpointStub, nil
		},
		// The real shaper runs sudo tc on Linux, even with shaping disabled.
		shaperFactory: func() shaper.Shaper { return noopShaper{} },
		dnsProxy:      dns.NewProxy("", 0, dnsHandler),
	}
}

type noopShaper struct{}

func (noopShaper) Start(string) error { return nil }
func (noopShaper) Clear(string)       {}

type serviceFake struct{}

func (service *serviceFake) Setup(nat.Options) (rules []interface{}, err error) {
	return nil, nil
}
func (service *serviceFake) Del([]interface{}) error { return nil }
func (service *serviceFake) Enable() error           { return nil }
func (service *serviceFake) Disable() error          { return nil }
