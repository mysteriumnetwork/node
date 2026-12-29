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

package connection

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"google.golang.org/protobuf/proto"

	"github.com/mysteriumnetwork/node/communication/nats"
	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/connection/connectionstate"
	"github.com/mysteriumnetwork/node/core/discovery/proposal"
	"github.com/mysteriumnetwork/node/core/ip"
	"github.com/mysteriumnetwork/node/core/location"
	"github.com/mysteriumnetwork/node/core/location/locationstate"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/p2p"
	"github.com/mysteriumnetwork/node/pb"
	"github.com/mysteriumnetwork/node/session"
	"github.com/mysteriumnetwork/node/session/connectivity"
	"github.com/mysteriumnetwork/node/trace"
)

type testContext struct {
	suite.Suite
	fakeConnectionFactory *connectionFactoryFake
	connManager           *connectionManager
	MockPaymentIssuer     *MockPaymentIssuer
	stubPublisher         *mocks.EventBus
	mockStatistics        connectionstate.Statistics
	fakeIPResolver        ip.Resolver
	fakeLocationResolver  location.OriginResolver
	config                Config
	statsReportInterval   time.Duration
	mockP2P               *mockP2PDialer
	mockTime              time.Time
	sync.RWMutex
}

var (
	consumerID            = identity.FromAddress("identity-1")
	consumerLocation      = locationstate.Location{Country: "CH"}
	activeProviderID      = identity.FromAddress("fake-node-1")
	hermesID              = common.HexToAddress("0x4e5")
	activeProviderContact = market.Contact{
		Type:       p2p.ContactTypeV1,
		Definition: p2p.ContactDefinition{},
	}
	activeServiceType = "fake-service"
	activeProposal    = proposal.PricedServiceProposal{
		ServiceProposal: market.ServiceProposal{
			ProviderID:  activeProviderID.Address,
			Contacts:    []market.Contact{activeProviderContact},
			ServiceType: activeServiceType,
			Location:    market.Location{},
		},
		Price: market.Price{
			PricePerHour: big.NewInt(1),
			PricePerGiB:  big.NewInt(2),
		},
	}
	activeProposalLookup = func() (proposal *proposal.PricedServiceProposal, err error) {
		return &activeProposal, nil
	}
	establishedSessionID = session.ID("session-100")
)

func (tc *testContext) SetupTest() {
	tc.Lock()
	defer tc.Unlock()

	tc.stubPublisher = mocks.NewEventBus()
	tc.mockStatistics = connectionstate.Statistics{
		BytesReceived: 10,
		BytesSent:     20,
	}
	tc.fakeConnectionFactory = &connectionFactoryFake{
		mockError: nil,
		mockConnection: &connectionMock{
			onStartReportStates: []fakeState{
				processStarted,
				connectingState,
				waitState,
				authenticatingState,
				getConfigState,
				assignIPState,
				connectedState,
			},
			onStopReportStates: []fakeState{
				exitingState,
				processExited,
			},
			onStartReportStats: tc.mockStatistics,
		},
	}

	tc.config = Config{
		IPCheck: IPCheckConfig{
			MaxAttempts:             3,
			SleepDurationAfterCheck: 1 * time.Millisecond,
		},
		KeepAlive: KeepAliveConfig{
			SendInterval:    100 * time.Millisecond,
			MaxSendErrCount: 5,
		},
		PriceDrop: PriceDropConfig{
			Enabled:       true,
			Percent:       10,
			CheckInterval: 5 * time.Minute,
		},
	}
	tc.fakeIPResolver = ip.NewResolverMock("ip")
	tc.fakeLocationResolver = &mockLocationResolver{}
	tc.statsReportInterval = 1 * time.Millisecond

	brokerConn := nats.StartConnectionMock()
	brokerConn.MockResponse("fake-node-1.p2p-config-exchange", []byte("123"))

	tc.mockP2P = &mockP2PDialer{&mockP2PChannel{}}
	tc.mockTime = time.Date(2000, time.January, 0, 10, 12, 3, 0, time.UTC)

	tc.connManager = NewManager(
		func(senderUUID string, channel p2p.Channel,
			consumer, provider identity.Identity, hermes common.Address, proposal proposal.PricedServiceProposal, price market.Price,
		) (PaymentIssuer, error) {
			tc.MockPaymentIssuer = &MockPaymentIssuer{
				stopChan: make(chan struct{}),
			}
			return tc.MockPaymentIssuer, nil
		},
		tc.fakeConnectionFactory.CreateConnection,
		tc.stubPublisher,
		tc.fakeIPResolver,
		tc.fakeLocationResolver,
		tc.config,
		tc.statsReportInterval,
		&mockValidator{},
		tc.mockP2P,
		func() {}, func() {},
		&mockPricer{},
	)
	tc.connManager.timeGetter = func() time.Time {
		return tc.mockTime
	}
}

func (tc *testContext) TestConnectValidatesTheGivenHermes() {
	validator := &mockValidator{errorToReturn: ErrInsufficientBalance}
	tc.connManager.validator = validator

	assert.Equal(tc.T(), ErrInsufficientBalance, tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(tc.T(), hermesID, validator.hermesID)
}

func (tc *testContext) TestWhenNoConnectionIsMadeStatusIsNotConnected() {
	assert.Exactly(tc.T(), connectionstate.Status{State: connectionstate.NotConnected}, tc.connManager.Status())
}

func (tc *testContext) TestOnConnectErrorStatusIsNotConnected() {
	tc.fakeConnectionFactory.mockError = errors.New("fatal connection error")

	assert.Error(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.NotConnected,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
}

func (tc *testContext) TestWhenManagerMadeConnectionStatusReturnsConnectedStateAndSessionId() {
	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.NoError(tc.T(), err)
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.Connected,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
}

func (tc *testContext) TestConnectedStatusIncludesProviderTunnelIP() {
	tc.fakeConnectionFactory.mockConnection.providerTunnelIP = "10.90.7.1"

	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})

	assert.NoError(tc.T(), err)
	assert.Equal(tc.T(), "10.90.7.1", tc.connManager.Status().ProviderTunnelIP)
}

func (tc *testContext) TestStatusReportsConnectingWhenConnectionIsInProgress() {
	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{}

	go func() {
		tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	}()

	waitABit()

	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.Connecting,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
	tc.connManager.Disconnect()
}

func (tc *testContext) TestStatusReportsNotConnected() {
	tc.fakeConnectionFactory.mockConnection.onStopReportStates = []fakeState{}
	tc.fakeConnectionFactory.mockConnection.stopBlock = make(chan struct{})
	defer func() {
		tc.fakeConnectionFactory.mockConnection.stopBlock = nil
	}()

	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.NoError(tc.T(), err)
	assert.Equal(tc.T(), connectionstate.Connected, tc.connManager.Status().State)

	go func() {
		assert.NoError(tc.T(), tc.connManager.Disconnect())
	}()

	waitABit()
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.Disconnecting,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)

	tc.fakeConnectionFactory.mockConnection.stopBlock <- struct{}{}

	tc.fakeConnectionFactory.mockConnection.reportState(exitingState)
	tc.fakeConnectionFactory.mockConnection.reportState(processExited)

	waitABit()
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.NotConnected,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
}

func (tc *testContext) TestConnectResultsInAlreadyConnectedErrorWhenConnectionExists() {
	assert.NoError(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(tc.T(), ErrAlreadyExists, tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
}

func (tc *testContext) TestDisconnectReturnsErrorWhenNoConnectionExists() {
	assert.Equal(tc.T(), ErrNoConnection, tc.connManager.Disconnect())
}

func (tc *testContext) TestReconnectingStatusIsReportedWhenOpenVpnGoesIntoReconnectingState() {
	assert.NoError(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	tc.fakeConnectionFactory.mockConnection.reportState(reconnectingState)
	waitABit()
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.Reconnecting,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
}

func (tc *testContext) TestDoubleDisconnectResultsInError() {
	assert.NoError(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(tc.T(), connectionstate.Connected, tc.connManager.Status().State)
	assert.NoError(tc.T(), tc.connManager.Disconnect())
	waitABit()
	assert.Equal(tc.T(), connectionstate.NotConnected, tc.connManager.Status().State)
	assert.Equal(tc.T(), ErrNoConnection, tc.connManager.Disconnect())
}

func (tc *testContext) TestTwoConnectDisconnectCyclesReturnNoError() {
	assert.NoError(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(tc.T(), connectionstate.Connected, tc.connManager.Status().State)
	assert.NoError(tc.T(), tc.connManager.Disconnect())
	waitABit()
	assert.Equal(tc.T(), connectionstate.NotConnected, tc.connManager.Status().State)

	assert.NoError(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
	assert.Equal(tc.T(), connectionstate.Connected, tc.connManager.Status().State)
	assert.NoError(tc.T(), tc.connManager.Disconnect())
	waitABit()
	assert.Equal(tc.T(), connectionstate.NotConnected, tc.connManager.Status().State)
}

func (tc *testContext) TestConnectFailsIfConnectionFactoryReturnsError() {
	tc.fakeConnectionFactory.mockError = errors.New("failed to create connection instance")
	assert.Error(tc.T(), tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{}))
}

func (tc *testContext) TestStatusIsConnectedWhenConnectCommandReturnsWithoutError() {
	tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.Equal(
		tc.T(),
		connectionstate.Status{
			StartedAt:        tc.mockTime,
			ConsumerID:       consumerID,
			ConsumerLocation: consumerLocation,
			HermesID:         hermesID,
			State:            connectionstate.Connected,
			SessionID:        establishedSessionID,
			Proposal:         activeProposal,
		},
		tc.connManager.Status(),
	)
}

func (tc *testContext) TestConnectingInProgressCanBeCanceled() {
	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{}
	tc.fakeConnectionFactory.mockConnection.onStopReportStates = []fakeState{}

	connectWaiter := &sync.WaitGroup{}
	connectWaiter.Add(1)
	var err error
	go func() {
		defer connectWaiter.Done()
		err = tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	}()

	waitABit()
	assert.Equal(tc.T(), connectionstate.Connecting, tc.connManager.Status().State)
	assert.NoError(tc.T(), tc.connManager.Disconnect())

	connectWaiter.Wait()

	assert.Equal(tc.T(), ErrConnectionCancelled, err)
}

func (tc *testContext) TestConnectMethodReturnsErrorIfConnectionExitsDuringConnect() {
	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{}
	tc.fakeConnectionFactory.mockConnection.onStopReportStates = []fakeState{}
	connectWaiter := sync.WaitGroup{}
	connectWaiter.Add(1)

	var err error
	go func() {
		defer connectWaiter.Done()
		err = tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	}()
	waitABit()
	tc.fakeConnectionFactory.mockConnection.reportState(processExited)
	connectWaiter.Wait()
	assert.Equal(tc.T(), ErrConnectionFailed, err)
}

func testPrice(perGiB, perHour int64) market.Price {
	return market.Price{PricePerGiB: big.NewInt(perGiB), PricePerHour: big.NewInt(perHour)}
}

// priceCheckLocation is the location of the sessions in the price-drop tests.
var priceCheckLocation = market.Location{IPType: "residential", Country: "DE"}

// usePriceDropCheck configures the price check and the pricer for the next sessions.
// It also stops the keepalive pings: the mock channel fails them, and the failure
// would disconnect the session on its own, hiding whether the price check did it.
func (tc *testContext) usePriceDropCheck(priceDrop PriceDropConfig, pricer *stubPricer) {
	tc.connManager.config.PriceDrop = priceDrop
	tc.connManager.config.KeepAlive.SendInterval = time.Hour
	tc.connManager.pricer = pricer
}

func (tc *testContext) connectAtPrice(price market.Price) {
	sessionProposal := activeProposal
	sessionProposal.Location = priceCheckLocation
	sessionProposal.Price = price
	err := tc.connManager.Connect(consumerID, hermesID, func() (*proposal.PricedServiceProposal, error) {
		return &sessionProposal, nil
	}, ConnectParams{})
	assert.NoError(tc.T(), err)
}

func (tc *testContext) waitForState(state connectionstate.State) {
	assert.Eventually(tc.T(), func() bool {
		return tc.connManager.Status().State == state
	}, 5*time.Second, time.Millisecond, "waiting for state %s", state)
}

func (tc *testContext) TestPriceDropDisconnect() {
	prices := testPrice
	enabled := PriceDropConfig{Enabled: true, Percent: 10, CheckInterval: time.Millisecond}
	disabled := PriceDropConfig{Enabled: false, Percent: 10, CheckInterval: time.Millisecond}

	for name, test := range map[string]struct {
		priceDrop        PriceDropConfig
		sessionPrice     market.Price
		currentPrice     market.Price
		wantDisconnected bool
	}{
		"per-GiB price fell by the percent":        {enabled, prices(100, 100), prices(90, 100), true},
		"per-hour price fell by the percent":       {enabled, prices(100, 100), prices(100, 90), true},
		"price fell by less than the percent":      {enabled, prices(100, 100), prices(91, 91), false},
		"price went up":                            {enabled, prices(100, 100), prices(150, 150), false},
		"price fell but the check is disabled":     {disabled, prices(100, 100), prices(1, 1), false},
		"price fell by more than a lower percent":  {PriceDropConfig{Enabled: true, Percent: 5, CheckInterval: time.Millisecond}, prices(100, 100), prices(94, 100), true},
		"price fell by less than a higher percent": {PriceDropConfig{Enabled: true, Percent: 50, CheckInterval: time.Millisecond}, prices(100, 100), prices(60, 60), false},
	} {
		tc.Run(name, func() {
			tc.SetupTest()
			tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{connectedState}
			pricer := &stubPricer{price: test.currentPrice}
			tc.usePriceDropCheck(test.priceDrop, pricer)

			tc.connectAtPrice(test.sessionPrice)

			if test.wantDisconnected {
				tc.waitForState(connectionstate.NotConnected)
				assert.Equal(tc.T(), int32(1), pricer.calls.Load(), "the first price check must disconnect")
				pricer.assertLookedUp(tc.T(), priceCheckLocation, activeServiceType)
				return
			}
			if test.priceDrop.Enabled {
				// Let the check compare the prices a few times before asserting that it kept the session.
				assert.Eventually(tc.T(), func() bool { return pricer.calls.Load() >= 3 }, 5*time.Second, time.Millisecond)
				pricer.assertLookedUp(tc.T(), priceCheckLocation, activeServiceType)
			} else {
				waitABit()
				assert.Zero(tc.T(), pricer.calls.Load(), "the disabled check must not look up the price")
			}
			assert.Equal(tc.T(), connectionstate.Connected, tc.connManager.Status().State)
			assert.NoError(tc.T(), tc.connManager.Disconnect())
		})
	}
}

func (tc *testContext) TestPriceDropCheckOfEndedSessionKeepsNextSession() {
	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{connectedState}
	pricer := &stubPricer{price: testPrice(50, 50), release: make(chan struct{})}
	tc.usePriceDropCheck(PriceDropConfig{Enabled: true, Percent: 10, CheckInterval: time.Millisecond}, pricer)

	// The first session starts at 100, and its first price lookup hangs.
	tc.connectAtPrice(testPrice(100, 100))
	assert.Eventually(tc.T(), func() bool { return pricer.calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	assert.NoError(tc.T(), tc.connManager.Disconnect())
	tc.waitForState(connectionstate.NotConnected)

	// The next session starts at the current price of 50 and checks it a few times.
	tc.connectAtPrice(testPrice(50, 50))
	tc.waitForState(connectionstate.Connected)
	assert.Eventually(tc.T(), func() bool { return pricer.calls.Load() >= 3 }, 5*time.Second, time.Millisecond)

	// The first session's lookup returns 50, a 50% drop from its own start price.
	// It must not disconnect the next session.
	// Never can return while its last check still runs, so the check must not read
	// tc.connManager, which the next test replaces.
	close(pricer.release)
	manager := tc.connManager
	assert.Never(tc.T(), func() bool {
		return manager.Status().State != connectionstate.Connected
	}, 100*time.Millisecond, time.Millisecond)
	assert.NoError(tc.T(), manager.Disconnect())
}

func TestPriceDropDefaults(t *testing.T) {
	// The defaults keep the behaviour from before the check was configurable.
	want := PriceDropConfig{Enabled: true, Percent: 10, CheckInterval: 5 * time.Minute}
	assert.Equal(t, want, DefaultConfig().PriceDrop)
	assert.Equal(t, want, PriceDropConfig{
		Enabled:       config.FlagPriceDropDisconnect.Value,
		Percent:       config.FlagPriceDropDisconnectPercent.Value,
		CheckInterval: config.FlagPriceDropDisconnectInterval.Value,
	})
}

func Test_priceDropPercent(t *testing.T) {
	wei := func(s string) *big.Int {
		v, ok := new(big.Int).SetString(s, 10)
		if !ok {
			t.Fatalf("bad number %q", s)
		}
		return v
	}

	for name, test := range map[string]struct {
		from, to *big.Int
		want     float64
	}{
		"fell by 10%":                  {big.NewInt(100), big.NewInt(90), 10},
		"fell by 9%":                   {big.NewInt(100), big.NewInt(91), 9},
		"went up":                      {big.NewInt(100), big.NewInt(110), -10},
		"unchanged":                    {big.NewInt(100), big.NewInt(100), 0},
		"fell to zero":                 {big.NewInt(100), big.NewInt(0), 100},
		"free price":                   {big.NewInt(0), big.NewInt(0), 0},
		"missing price":                {nil, big.NewInt(1), 0},
		"prices above the int64 range": {wei("20000000000000000000"), wei("18000000000000000000"), 10},
	} {
		t.Run(name, func(t *testing.T) {
			assert.InDelta(t, test.want, priceDropPercent(test.from, test.to), 1e-9)
		})
	}
}

func TestPriceDropConfig_Validate(t *testing.T) {
	for name, test := range map[string]struct {
		config  PriceDropConfig
		wantErr bool
	}{
		"default":                     {DefaultConfig().PriceDrop, false},
		"disabled with empty values":  {PriceDropConfig{}, false},
		"zero percent":                {PriceDropConfig{Enabled: true, Percent: 0, CheckInterval: time.Minute}, true},
		"negative percent":            {PriceDropConfig{Enabled: true, Percent: -5, CheckInterval: time.Minute}, true},
		"percent above 100":           {PriceDropConfig{Enabled: true, Percent: 101, CheckInterval: time.Minute}, true},
		"percent is not a number":     {PriceDropConfig{Enabled: true, Percent: math.NaN(), CheckInterval: time.Minute}, true},
		"zero interval":               {PriceDropConfig{Enabled: true, Percent: 10}, true},
		"interval without a unit":     {PriceDropConfig{Enabled: true, Percent: 10, CheckInterval: 300}, true},
		"interval below one second":   {PriceDropConfig{Enabled: true, Percent: 10, CheckInterval: 999 * time.Millisecond}, true},
		"100 percent and an interval": {PriceDropConfig{Enabled: true, Percent: 100, CheckInterval: time.Second}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := test.config.Validate()
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func (tc *testContext) Test_PaymentManager_WhenManagerMadeConnectionIsStarted() {
	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	waitABit()
	assert.NoError(tc.T(), err)
	assert.True(tc.T(), tc.MockPaymentIssuer.StartCalled())
}

func (tc *testContext) Test_PaymentManager_OnConnectErrorIsStopped() {
	tc.fakeConnectionFactory.mockConnection.onStartReturnError = errors.New("fatal connection error")
	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.Error(tc.T(), err)
	assert.True(tc.T(), tc.MockPaymentIssuer.StopCalled())
}

func (tc *testContext) Test_SessionEndPublished_OnConnectError() {
	tc.stubPublisher.Clear()

	tc.fakeConnectionFactory.mockConnection.onStartReturnError = errors.New("fatal connection error")
	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.Error(tc.T(), err)

	history := tc.stubPublisher.GetEventHistory()

	found := false

	for _, v := range history {
		if v.Topic == connectionstate.AppTopicConnectionSession {
			event := v.Event.(connectionstate.AppEventConnectionSession)
			if event.Status == connectionstate.SessionEndedStatus {
				found = true

				assert.Equal(tc.T(), connectionstate.SessionEndedStatus, event.Status)
				assert.Equal(tc.T(), consumerID, event.SessionInfo.ConsumerID)
				assert.Equal(tc.T(), establishedSessionID, event.SessionInfo.SessionID)
				assert.Equal(tc.T(), activeProposal.ProviderID, event.SessionInfo.Proposal.ProviderID)
				assert.Equal(tc.T(), activeProposal.ServiceType, event.SessionInfo.Proposal.ServiceType)
			}
		}
	}

	assert.True(tc.T(), found)
}

func (tc *testContext) Test_ManagerPublishesEvents() {
	tc.stubPublisher.Clear()

	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{
		connectedState,
	}

	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.NoError(tc.T(), err)

	waitABit()

	history := tc.stubPublisher.GetEventHistory()
	assert.True(tc.T(), len(history) >= 4)

	// Check if published to all expected topics.
	expectedTopics := [...]string{connectionstate.AppTopicConnectionStatistics, connectionstate.AppTopicConnectionState, connectionstate.AppTopicConnectionSession}
	for _, v := range expectedTopics {
		var published bool
		for _, h := range history {
			if v == h.Topic {
				published = true
			}
		}
		tc.Assert().Truef(published, "expected publish event to %s", v)
	}

	// Statistics also go to the connection's own topic, for subscribers of one connection.
	ownTopic := connectionstate.AppTopicConnectionStatisticsOf(tc.connManager.UUID())
	var ownPublished bool
	for _, h := range history {
		if h.Topic == ownTopic {
			ownPublished = true
			tc.Assert().Equal(tc.connManager.UUID(), h.Event.(connectionstate.AppEventConnectionStatistics).UUID)
		}
	}
	tc.Assert().Truef(ownPublished, "expected publish event to %s", ownTopic)

	// Check received events data.
	for _, v := range history {
		if v.Topic == connectionstate.AppTopicConnectionStatistics {
			event := v.Event.(connectionstate.AppEventConnectionStatistics)
			assert.True(tc.T(), event.Stats.BytesReceived == tc.mockStatistics.BytesReceived)
			assert.True(tc.T(), event.Stats.BytesSent == tc.mockStatistics.BytesSent)
		}
		if v.Topic == connectionstate.AppTopicConnectionState && v.Event.(connectionstate.AppEventConnectionState).State == connectionstate.Connected {
			event := v.Event.(connectionstate.AppEventConnectionState)
			assert.Equal(tc.T(), connectionstate.Connected, event.State)
			assert.Equal(tc.T(), consumerID, event.SessionInfo.ConsumerID)
			assert.Equal(tc.T(), establishedSessionID, event.SessionInfo.SessionID)
			assert.Equal(tc.T(), activeProposal.ProviderID, event.SessionInfo.Proposal.ProviderID)
			assert.Equal(tc.T(), activeProposal.ServiceType, event.SessionInfo.Proposal.ServiceType)
		}
		if v.Topic == connectionstate.AppTopicConnectionState && v.Event.(connectionstate.AppEventConnectionState).State == connectionstate.StateIPNotChanged {
			event := v.Event.(connectionstate.AppEventConnectionState)
			assert.Equal(tc.T(), connectionstate.StateIPNotChanged, event.State)
			assert.Equal(tc.T(), consumerID, event.SessionInfo.ConsumerID)
			assert.Equal(tc.T(), establishedSessionID, event.SessionInfo.SessionID)
			assert.Equal(tc.T(), activeProposal.ProviderID, event.SessionInfo.Proposal.ProviderID)
			assert.Equal(tc.T(), activeProposal.ServiceType, event.SessionInfo.Proposal.ServiceType)
		}
		if v.Topic == connectionstate.AppTopicConnectionSession {
			event := v.Event.(connectionstate.AppEventConnectionSession)
			assert.Equal(tc.T(), connectionstate.SessionCreatedStatus, event.Status)
			assert.Equal(tc.T(), consumerID, event.SessionInfo.ConsumerID)
			assert.Equal(tc.T(), establishedSessionID, event.SessionInfo.SessionID)
			assert.Equal(tc.T(), activeProposal.ProviderID, event.SessionInfo.Proposal.ProviderID)
			assert.Equal(tc.T(), activeProposal.ServiceType, event.SessionInfo.Proposal.ServiceType)
		}
	}
}

func (tc *testContext) Test_ManagerNotifiesAboutSessionIPNotChanged() {
	tc.stubPublisher.Clear()

	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{
		connectedState,
	}

	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.NoError(tc.T(), err)

	assert.Eventually(tc.T(), func() bool {
		// Check that state event with StateIPNotChanged status was called.
		history := tc.stubPublisher.GetEventHistory()
		for _, v := range history {
			if v.Topic == connectionstate.AppTopicConnectionState && v.Event.(connectionstate.AppEventConnectionState).State == connectionstate.StateIPNotChanged {
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	// Check that status sender was called with status code.
	expectedStatusMsg := &pb.SessionStatus{
		ConsumerID: consumerID.Address,
		SessionID:  string(establishedSessionID),
		Code:       uint32(connectivity.StatusSessionIPNotChanged),
		Message:    "",
	}
	assert.True(
		tc.T(),
		proto.Equal(expectedStatusMsg, tc.mockP2P.ch.getSentMsg()),
		fmt.Sprintf("Session status are not equal:\nexpected: %v\nactual:  %v", expectedStatusMsg, tc.mockP2P.ch.getSentMsg()),
	)
}

func (tc *testContext) Test_ManagerNotifiesAboutSuccessfulConnection() {
	tc.stubPublisher.Clear()

	tc.fakeConnectionFactory.mockConnection.onStartReportStates = []fakeState{
		connectedState,
	}

	// Simulate IP change.
	tc.connManager.ipResolver = ip.NewResolverMockMultiple("127.0.0.1", "10.0.0.4", "10.0.5")

	err := tc.connManager.Connect(consumerID, hermesID, activeProposalLookup, ConnectParams{})
	assert.NoError(tc.T(), err)

	waitABit()

	// Check that state event with StateIPNotChanged status was not called.
	history := tc.stubPublisher.GetEventHistory()
	var ipNotChangedEvent *mocks.EventBusEntry
	for _, v := range history {
		if v.Topic == connectionstate.AppTopicConnectionState && v.Event.(connectionstate.AppEventConnectionState).State == connectionstate.StateIPNotChanged {
			ipNotChangedEvent = &v
		}
	}
	assert.Nil(tc.T(), ipNotChangedEvent)

	// Check that status sender was called with status code.
	expectedStatusMsg := &pb.SessionStatus{
		ConsumerID: consumerID.Address,
		SessionID:  string(establishedSessionID),
		Code:       uint32(connectivity.StatusConnectionOk),
		Message:    "",
	}
	assert.True(
		tc.T(),
		proto.Equal(expectedStatusMsg, tc.mockP2P.ch.getSentMsg()),
		fmt.Sprintf("Session status are not equal:\nexpected: %v\nactual:  %v", expectedStatusMsg, tc.mockP2P.ch.getSentMsg()),
	)
}

func TestConnectionManagerSuite(t *testing.T) {
	suite.Run(t, new(testContext))
}

func waitABit() {
	// usually time.Sleep call gives a chance for other goroutines to kick in
	// important when testing async code
	time.Sleep(10 * time.Millisecond)
}

type MockPaymentIssuer struct {
	startCalled bool
	stopCalled  bool
	MockError   error
	stopChan    chan struct{}
	sync.Mutex
}

func (mpm *MockPaymentIssuer) Start() error {
	mpm.Lock()
	mpm.startCalled = true
	mpm.Unlock()
	<-mpm.stopChan
	return mpm.MockError
}

func (mpm *MockPaymentIssuer) StartCalled() bool {
	mpm.Lock()
	defer mpm.Unlock()
	return mpm.startCalled
}

func (mpm *MockPaymentIssuer) StopCalled() bool {
	mpm.Lock()
	defer mpm.Unlock()
	return mpm.stopCalled
}

func (mpm *MockPaymentIssuer) Stop() {
	mpm.Lock()
	defer mpm.Unlock()
	mpm.stopCalled = true
	close(mpm.stopChan)
}

func (mpm *MockPaymentIssuer) SetSessionID(string) {
}

type mockP2PDialer struct {
	ch *mockP2PChannel
}

func (m mockP2PDialer) Dial(ctx context.Context, consumerID identity.Identity, providerID identity.Identity, serviceType string, contactDef p2p.ContactDefinition, tracer *trace.Tracer) (p2p.Channel, error) {
	return m.ch, nil
}

type mockP2PChannel struct {
	status proto.Message
	lock   sync.Mutex
}

func (m *mockP2PChannel) Conn() p2p.ServiceConn {
	return &net.UDPConn{}
}

func (m *mockP2PChannel) getSentMsg() proto.Message {
	m.lock.Lock()
	defer m.lock.Unlock()
	return m.status
}

func (m *mockP2PChannel) Send(_ context.Context, topic string, msg *p2p.Message) (*p2p.Message, error) {
	switch topic {
	case p2p.TopicSessionCreate:
		res := &pb.SessionResponse{
			ID: string(establishedSessionID),
		}
		return p2p.ProtoMessage(res), nil
	case p2p.TopicSessionStatus:
		m.lock.Lock()
		m.status = &pb.SessionStatus{}
		msg.UnmarshalProto(m.status)
		m.lock.Unlock()

		return nil, nil
	case p2p.TopicSessionAcknowledge:
		return nil, nil
	}

	return nil, errors.New("unexpected error")
}

func (m *mockP2PChannel) Handle(topic string, handler p2p.HandlerFunc) {
}

func (m *mockP2PChannel) Tracer() *trace.Tracer {
	return nil
}

func (m *mockP2PChannel) ServiceConn() p2p.ServiceConn {
	raddr, _ := net.ResolveUDPAddr("udp", "127.0.0.1:12345")
	conn, _ := net.DialUDP("udp", nil, raddr)
	return conn
}

func (m *mockP2PChannel) Close() error {
	return nil
}

func (m *mockP2PChannel) ID() string {
	return fmt.Sprintf("%p", m)
}

type mockValidator struct {
	errorToReturn error
	hermesID      common.Address
}

func (mv *mockValidator) Validate(chainID int64, consumerID identity.Identity, hermesID common.Address, price market.Price) error {
	mv.hermesID = hermesID
	return mv.errorToReturn
}

type mockLocationResolver struct{}

func (mlr *mockLocationResolver) GetOrigin() locationstate.Location {
	return consumerLocation
}

// stubPricer returns a fixed price, counts the lookups and records what was looked up.
// If release is set, the first lookup waits until release is closed.
type stubPricer struct {
	price   market.Price
	release chan struct{}
	calls   atomic.Int32

	mu      sync.Mutex
	lookups []string
}

func (sp *stubPricer) GetCurrentPrice(nodeType string, country string, serviceType string) (market.Price, error) {
	sp.mu.Lock()
	sp.lookups = append(sp.lookups, nodeType+"/"+country+"/"+serviceType)
	sp.mu.Unlock()

	if sp.calls.Add(1) == 1 && sp.release != nil {
		<-sp.release
	}
	return sp.price, nil
}

// assertLookedUp asserts that every lookup was for the session's location and service type.
func (sp *stubPricer) assertLookedUp(t *testing.T, location market.Location, serviceType string) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	assert.NotEmpty(t, sp.lookups)
	for _, lookup := range sp.lookups {
		assert.Equal(t, location.IPType+"/"+location.Country+"/"+serviceType, lookup)
	}
}

type mockPricer struct{}

func (mp *mockPricer) GetCurrentPrice(nodeType string, country string, serviceType string) (market.Price, error) {
	return market.Price{
		PricePerHour: big.NewInt(1),
		PricePerGiB:  big.NewInt(1),
	}, nil
}
