/*
 * Copyright (C) 2019 The "MysteriumNetwork/node" Authors.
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
	"errors"
	"testing"
	"time"

	"github.com/mysteriumnetwork/node/core/policy/localcopy"
	"github.com/mysteriumnetwork/node/core/policy/requested"

	"github.com/mysteriumnetwork/node/core/location/locationstate"
	"github.com/mysteriumnetwork/node/core/service/servicestate"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/p2p"
	"github.com/mysteriumnetwork/node/requests"
	"github.com/mysteriumnetwork/node/utils/netutil"
	"github.com/stretchr/testify/assert"
)

var (
	serviceType        = "the-very-awesome-test-service-type"
	mockPolicyOracle   = localcopy.NewOracle(requests.NewHTTPClient("0.0.0.0", requests.DefaultTimeout), "http://policy.localhost/", 1*time.Minute, true)
	mockPolicyProvider = requested.NewRequestedProvider(requests.NewHTTPClient("0.0.0.0", requests.DefaultTimeout), "http://policy.localhost/")
)

func init() {
	netutil.LogNetworkStats = func() {}
}

func TestManager_StartRemovesServiceFromPoolIfServiceCrashes(t *testing.T) {
	registry := NewRegistry()
	mockCopy := *serviceMock
	mockCopy.onStartReturnError = errors.New("some error")
	registry.Register(serviceType, func(options Options) (Service, error) {
		return &mockCopy, nil
	})

	discovery := mockDiscovery{}
	discoveryFactory := MockDiscoveryFactoryFunc(&discovery)
	manager := NewManager(
		registry,
		discoveryFactory,
		mocks.NewEventBus(),
		mockPolicyOracle,
		mockPolicyProvider,
		&mockP2PListener{}, nil, nil, mockLocationResolver{},
	)
	_, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
	assert.Nil(t, err)

	discovery.Wait()
	assert.Len(t, manager.servicePool.List(), 0)
}

func TestManager_StartDoesNotAnnounceServiceThatCannotBePrepared(t *testing.T) {
	portTaken := errors.New("port is taken")
	service := &preparedService{prepareErr: portTaken}
	discovery := &countingDiscovery{}
	manager := preparedServiceManager(service, discovery, &mockP2PListener{})

	_, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
	assert.ErrorIs(t, err, portTaken)
	assert.Empty(t, manager.List(false))
	assert.Zero(t, discovery.starts)
}

func TestManager_StartStopsPreparedServiceIfListenFails(t *testing.T) {
	noBroker := errors.New("no broker")
	service := &preparedService{}
	discovery := &countingDiscovery{}
	manager := preparedServiceManager(service, discovery, &failingP2PListener{err: noBroker})

	_, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
	assert.ErrorIs(t, err, noBroker)
	assert.Empty(t, manager.List(false))
	assert.Equal(t, 1, service.stops)
	assert.Equal(t, 1, discovery.starts)
	assert.Equal(t, 1, discovery.stops)
}

func TestManager_StartDoesNotCrashIfStoppedByUser(t *testing.T) {
	registry := NewRegistry()
	mockCopy := *serviceMock
	mockCopy.mockProcess = make(chan struct{})
	registry.Register(serviceType, func(options Options) (Service, error) {
		return &mockCopy, nil
	})

	discovery := mockDiscovery{}
	discoveryFactory := MockDiscoveryFactoryFunc(&discovery)
	manager := NewManager(
		registry,
		discoveryFactory,
		mocks.NewEventBus(),
		mockPolicyOracle,
		mockPolicyProvider,
		&mockP2PListener{}, nil, nil,
		mockLocationResolver{},
	)
	id, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
	assert.Nil(t, err)
	err = manager.Stop(id)
	assert.Nil(t, err)
	discovery.Wait()
	assert.Len(t, manager.servicePool.List(), 0)
}

func TestManager_StopReturnsErrorIfServiceAlreadyRemoved(t *testing.T) {
	manager := &Manager{servicePool: NewPool(mocks.NewEventBus())}
	manager.servicePool.Add(&Instance{
		ID:             "id",
		Type:           serviceType,
		service:        &mockService{},
		eventPublisher: mocks.NewEventBus(),
	})

	assert.NoError(t, manager.Stop("id"))
	assert.Equal(t, ErrNoSuchInstance, manager.Stop("id"))
}

func TestManager_StartReturnsRunningService(t *testing.T) {
	for i := 0; i < 100; i++ {
		registry := NewRegistry()
		mockCopy := *serviceMock
		mockCopy.mockProcess = make(chan struct{})
		registry.Register(serviceType, func(options Options) (Service, error) {
			return &mockCopy, nil
		})

		discovery := mockDiscovery{}
		manager := NewManager(
			registry,
			MockDiscoveryFactoryFunc(&discovery),
			mocks.NewEventBus(),
			mockPolicyOracle,
			mockPolicyProvider,
			&mockP2PListener{}, nil, nil,
			mockLocationResolver{},
		)
		id, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
		assert.NoError(t, err)

		instance := manager.Service(id)
		assert.Equal(t, servicestate.Running, instance.State())

		assert.NoError(t, manager.Stop(id))
		discovery.Wait()
		assert.Equal(t, servicestate.NotRunning, instance.State())
	}
}

func TestManager_StopSendsEvent_SucceedsAndPublishesEvent(t *testing.T) {
	registry := NewRegistry()
	mockCopy := *serviceMock
	mockCopy.mockProcess = make(chan struct{})
	registry.Register(serviceType, func(options Options) (Service, error) {
		return &mockCopy, nil
	})

	discovery := mockDiscovery{}
	discoveryFactory := MockDiscoveryFactoryFunc(&discovery)
	eventBus := &mockPublisher{}
	manager := NewManager(
		registry,
		discoveryFactory,
		eventBus,
		mockPolicyOracle,
		mockPolicyProvider,
		&mockP2PListener{}, nil, nil,
		mockLocationResolver{},
	)

	id, err := manager.Start(identity.FromAddress(proposalMock.ProviderID), serviceType, nil, struct{}{})
	assert.NoError(t, err)

	services := manager.servicePool.List()

	var serviceID ID
	for k := range services {
		serviceID = services[k].ID
	}

	err = manager.Stop(id)
	assert.NoError(t, err)

	time.Sleep(time.Millisecond * 30)

	eventBus.lock.Lock()
	defer eventBus.lock.Unlock()

	assert.Equal(t, servicestate.AppTopicServiceStatus, eventBus.publishedTopic)

	var matchFound bool
	expectedPayload := servicestate.AppEventServiceStatus{ID: string(serviceID), ProviderID: "", Type: "", Status: "NotRunning"}
	for i := range eventBus.publishedData {
		e, ok := eventBus.publishedData[i].(servicestate.AppEventServiceStatus)
		if !ok {
			continue
		}
		if e.Status == expectedPayload.Status && e.ID == expectedPayload.ID {
			matchFound = true
			break
		}
	}
	assert.True(t, matchFound)
}

type preparedService struct {
	serviceFake
	prepareErr error
	stops      int
}

func (s *preparedService) Prepare(*Instance) error { return s.prepareErr }
func (s *preparedService) Stop() error             { s.stops++; return nil }

type countingDiscovery struct {
	mockDiscovery
	starts, stops int
}

func (d *countingDiscovery) Start(identity.Identity, func() market.ServiceProposal) { d.starts++ }
func (d *countingDiscovery) Stop()                                                  { d.stops++ }

func preparedServiceManager(service Service, discovery Discovery, listener p2p.Listener) *Manager {
	registry := NewRegistry()
	registry.Register(serviceType, func(options Options) (Service, error) {
		return service, nil
	})
	return NewManager(
		registry,
		MockDiscoveryFactoryFunc(discovery),
		mocks.NewEventBus(),
		mockPolicyOracle,
		mockPolicyProvider,
		listener, nil, nil,
		mockLocationResolver{},
	)
}

type failingP2PListener struct {
	mockP2PListener
	err error
}

func (l *failingP2PListener) Listen(identity.Identity, string, func(ch p2p.Channel)) (func(), error) {
	return func() {}, l.err
}

type mockP2PListener struct {
}

func (m mockP2PListener) GetContact() market.Contact {
	return market.Contact{}
}

func (m mockP2PListener) Listen(_ identity.Identity, serviceType string, channelHandler func(ch p2p.Channel)) (func(), error) {
	return func() {}, nil
}

type mockLocationResolver struct {
}

func (m mockLocationResolver) DetectLocation() (locationstate.Location, error) {
	return locationstate.Location{}, nil
}
