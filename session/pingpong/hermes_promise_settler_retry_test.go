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

package pingpong

import (
	"encoding/hex"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/identity/registry"
	"github.com/mysteriumnetwork/node/session/pingpong/event"
	"github.com/mysteriumnetwork/payments/bindings"
	"github.com/mysteriumnetwork/payments/client"
	"github.com/mysteriumnetwork/payments/crypto"
	"github.com/mysteriumnetwork/payments/units"
	"github.com/stretchr/testify/assert"
)

// With the unsettled amount above MaxUnSettledAmount, every
// incoming Hermes promise starts a new settlement request, even right after
// the previous request failed. With a promise every ~20 s this sends a new
// request to the transactor every ~20 s.
func TestPromiseSettler_RetriesOnEveryPromiseAfterFailure(t *testing.T) {
	const promises = 5
	rateLimit := errors.New(`{"error":"Rate limit exceeded please try again later"}`)

	settled := units.FloatEthToBigIntWei(100)
	unsettled := units.FloatEthToBigIntWei(21) // above MaxUnSettledAmount (20)
	amount := new(big.Int).Add(settled, unsettled)
	promise := crypto.Promise{Amount: amount, Fee: big.NewInt(5000), R: make([]byte, 32)}

	channelProvider := &mockHermesChannelProvider{
		channelToReturn: NewHermesChannel("1", mockID, hermesID,
			client.ProviderChannel{Stake: big.NewInt(0), Settled: settled},
			HermesPromise{Promise: promise}, beneficiaryID),
	}

	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			mockID: {registered: true, settleInProgress: map[common.Address]struct{}{}},
		},
		transactor: &mockTransactor{
			feesToReturn: registry.FeesResponse{Fee: big.NewInt(5000)},
		},
		hermesCallerFactory: (&mockHermesCallerFactory{}).Get,
		hermesURLGetter:     &mockHermesURLGetter{},
		bc: &mockProviderChannelStatusProvider{
			calculatedFees: big.NewInt(20000),
			subCancel:      func() {},
			headerToReturn: &types.Header{Number: big.NewInt(0)},
		},
		channelProvider:          channelProvider,
		config:                   cfg,
		settleQueue:              make(chan receivedPromise, promises),
		settlementHistoryStorage: &settlementHistoryStorageMock{},
		publisher:                &mockPublisher{publicationChan: make(chan testEvent, 10)},
	}

	requests := 0
	settleFunc := func(crypto.Promise) (string, error) {
		requests++
		return "", rateLimit
	}

	for i := 0; i < promises; i++ {
		settler.handleHermesPromiseReceived(event.AppEventHermesPromise{
			HermesID:   hermesID,
			ProviderID: mockID,
			Promise:    promise,
		})
		select {
		case p := <-settler.settleQueue:
			_ = settler.settle(settleFunc, p.provider, p.hermesID, p.promise, p.beneficiary, settled, p.maxFee)
		default:
		}
	}

	assert.Equal(t, 1, requests, "after a failed settlement request the node should back off instead of sending a new request on every promise")
}

// The wait only applies while it lasts: before it ends needsSettling says no, after it ends the
// normal decision is made again.
func TestPromiseSettler_needsSettlingWaitsAfterFailedSettlement(t *testing.T) {
	settler := hermesPromiseSettler{}
	promise := crypto.Promise{Amount: units.FloatEthToBigIntWei(21)} // example: above MaxUnSettledAmount (20)
	channel := NewHermesChannel("1", mockID, hermesID,
		client.ProviderChannel{Stake: big.NewInt(0), Settled: big.NewInt(0)},
		HermesPromise{Promise: promise}, beneficiaryID)

	waiting := settlementState{
		registered:           true,
		settleInProgress:     map[common.Address]struct{}{},
		autoSettleRetryAfter: map[common.Address]time.Time{hermesID: time.Now().Add(time.Hour)},
	}
	needs, _ := settler.needsSettling(waiting, cfg.BalanceThreshold, cfg.MaxFeeThreshold, cfg.MinAutoSettleAmount, cfg.MaxUnSettledAmount, channel, 0)
	assert.False(t, needs)

	expired := settlementState{
		registered:           true,
		settleInProgress:     map[common.Address]struct{}{},
		autoSettleRetryAfter: map[common.Address]time.Time{hermesID: time.Now().Add(-time.Second)},
	}
	needs, _ = settler.needsSettling(expired, cfg.BalanceThreshold, cfg.MaxFeeThreshold, cfg.MinAutoSettleAmount, cfg.MaxUnSettledAmount, channel, 0)
	assert.True(t, needs)

	otherHermes := settlementState{
		registered:           true,
		settleInProgress:     map[common.Address]struct{}{},
		autoSettleRetryAfter: map[common.Address]time.Time{common.HexToAddress("0x3"): time.Now().Add(time.Hour)},
	}
	needs, _ = settler.needsSettling(otherHermes, cfg.BalanceThreshold, cfg.MaxFeeThreshold, cfg.MinAutoSettleAmount, cfg.MaxUnSettledAmount, channel, 0)
	assert.True(t, needs, "a wait for one hermes must not block another")
}

// A manual settlement (ForceSettle, settle button) calls settle directly and is never held back by
// the wait.
func TestPromiseSettler_settleNotBlockedByWait(t *testing.T) {
	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			mockID: {
				registered:           true,
				settleInProgress:     map[common.Address]struct{}{},
				autoSettleRetryAfter: map[common.Address]time.Time{hermesID: time.Now().Add(time.Hour)},
			},
		},
		transactor:          &mockTransactor{feesToReturn: registry.FeesResponse{Fee: big.NewInt(5000)}},
		hermesCallerFactory: (&mockHermesCallerFactory{}).Get,
		hermesURLGetter:     &mockHermesURLGetter{},
		bc:                  &mockProviderChannelStatusProvider{calculatedFees: big.NewInt(20000)},
	}

	requests := 0
	settleFunc := func(crypto.Promise) (string, error) {
		requests++
		return "", errors.New("example failure")
	}
	promise := crypto.Promise{Amount: big.NewInt(35000), Fee: big.NewInt(5000), R: make([]byte, 32)}

	err := settler.settle(settleFunc, mockID, hermesID, promise, beneficiaryID, big.NewInt(6000), nil)
	assert.Error(t, err)
	assert.Equal(t, 1, requests)
}

// A settlement that is refused because another one is running is not a failed request and must not
// start or change the wait.
func TestPromiseSettler_settleInProgressDoesNotStartWait(t *testing.T) {
	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			mockID: {
				registered:       true,
				settleInProgress: map[common.Address]struct{}{hermesID: {}},
			},
		},
	}

	err := settler.settle(func(crypto.Promise) (string, error) { return "", nil }, mockID, hermesID, crypto.Promise{}, beneficiaryID, nil, nil)
	assert.Error(t, err)
	_, waiting := settler.currentState[mockID].autoSettleRetryAfter[hermesID]
	assert.False(t, waiting)
}

// A successful settlement clears an earlier wait, so automatic settlement works normally again.
func TestPromiseSettler_successfulSettleClearsWait(t *testing.T) {
	transactorFee := big.NewInt(5000)
	expectedChannel, err := hex.DecodeString("d0bb35eb0e4a0c972f2c154f91cf676b804762bef69c7fe4cef38642c3ac7ffc")
	assert.NoError(t, err)
	expectedR, err := hex.DecodeString("d56e23228dc2c7d2cc2e0ee08d7d6e5be6aa196c9f95046d83fab06913d2a9c2")
	assert.NoError(t, err)
	var arr, r [32]byte
	copy(arr[:], expectedChannel)
	copy(r[:], expectedR)

	provider := identity.Identity{Address: "0x92fE1c838b08dB4c072DDa805FB4292d9b76B5E7"}
	hermes := common.HexToAddress("0x07b5fD382b5e375F202184052BeF2C50b3B1404F")

	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			provider: {
				registered:           true,
				settleInProgress:     map[common.Address]struct{}{},
				autoSettleRetryAfter: map[common.Address]time.Time{hermes: time.Now().Add(time.Hour)},
			},
		},
		transactor: &mockTransactor{
			idToReturn:    "123",
			queueToReturn: registry.QueueResponse{State: "done"},
			feesToReturn:  registry.FeesResponse{Fee: transactorFee},
		},
		hermesCallerFactory: (&mockHermesCallerFactory{}).Get,
		hermesURLGetter:     &mockHermesURLGetter{},
		bc: &mockProviderChannelStatusProvider{
			calculatedFees:        big.NewInt(20000),
			subCancel:             func() {},
			promiseEventsToReturn: []bindings.HermesImplementationPromiseSettled{{ChannelId: arr, Lock: r}},
			headerToReturn:        &types.Header{Number: big.NewInt(0)},
		},
		channelProvider:          &mockHermesChannelProvider{},
		config:                   HermesPromiseSettlerConfig{SettlementCheckTimeout: time.Millisecond * 50},
		settlementHistoryStorage: &settlementHistoryStorageMock{},
		publisher:                &mockPublisher{publicationChan: make(chan testEvent, 10)},
	}

	promise := crypto.Promise{Fee: transactorFee, Amount: big.NewInt(35000), R: r[:]}
	err = settler.settle(func(crypto.Promise) (string, error) { return "", nil }, provider, hermes, promise, common.Address{}, big.NewInt(6000), nil)
	assert.NoError(t, err)

	_, waiting := settler.currentState[provider].autoSettleRetryAfter[hermes]
	assert.False(t, waiting)
}

// The wait uses the channel resync interval: never below the 15 minute floor, plus up to half the
// interval of jitter.
func TestPromiseSettler_autoSettleRetryDelay(t *testing.T) {
	for _, configured := range []time.Duration{0, time.Minute, defaultChannelResyncInterval, 30 * time.Minute} {
		interval := clampResyncInterval(configured)
		for i := 0; i < 1000; i++ {
			d := autoSettleRetryDelay(configured)
			assert.GreaterOrEqual(t, d, interval)
			assert.Less(t, d, interval+interval/2)
		}
	}
}

// countingSettleTransactor counts settlement requests sent to the transactor.
type countingSettleTransactor struct {
	*mockTransactor
	mu    sync.Mutex
	calls int
}

func (c *countingSettleTransactor) SettleAndRebalance(hermesID, providerID string, promise crypto.Promise) (string, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.mockTransactor.SettleAndRebalance(hermesID, providerID, promise)
}

func (c *countingSettleTransactor) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// A request that was queued before an earlier settlement failed is dropped by the settlement
// listener while the wait lasts, so nothing is sent to the transactor.
func TestPromiseSettler_listenerSkipsQueuedRequestDuringWait(t *testing.T) {
	settled := units.FloatEthToBigIntWei(100)
	promise := crypto.Promise{Amount: new(big.Int).Add(settled, units.FloatEthToBigIntWei(21)), Fee: big.NewInt(5000), R: make([]byte, 32)}
	tr := &countingSettleTransactor{mockTransactor: &mockTransactor{
		feesToReturn: registry.FeesResponse{Fee: big.NewInt(5000)},
		settleError:  errors.New("example failure"),
	}}

	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			mockID: {
				registered:           true,
				settleInProgress:     map[common.Address]struct{}{},
				autoSettleRetryAfter: map[common.Address]time.Time{hermesID: time.Now().Add(time.Hour)},
			},
		},
		transactor:              tr,
		hermesCallerFactory:     (&mockHermesCallerFactory{}).Get,
		hermesURLGetter:         &mockHermesURLGetter{},
		bc:                      &mockProviderChannelStatusProvider{calculatedFees: big.NewInt(20000)},
		addressProvider:         newMockAddressProvider(),
		beneficiaryLocalStorage: newMockAddressStorage(),
		channelProvider: &mockHermesChannelProvider{channelToReturn: NewHermesChannel("1", mockID, hermesID,
			client.ProviderChannel{Stake: big.NewInt(0), Settled: settled}, HermesPromise{Promise: promise}, beneficiaryID)},
		config:      cfg,
		settleQueue: make(chan receivedPromise, 1),
		stop:        make(chan struct{}),
	}
	settler.settleQueue <- receivedPromise{provider: mockID, hermesID: hermesID, promise: promise, beneficiary: beneficiaryID}

	done := make(chan struct{})
	go func() {
		settler.listenForSettlementRequests()
		close(done)
	}()
	assert.Eventually(t, func() bool { return len(settler.settleQueue) == 0 }, time.Second, time.Millisecond)
	// Give a settlement started by mistake time to reach the transactor.
	time.Sleep(100 * time.Millisecond)
	close(settler.stop)
	<-done

	assert.Equal(t, 0, tr.count())
}

// handleHermesPromiseReceived queues a settlement while it holds the settler lock. When the queue is
// full it waits there, so the listener has to keep emptying the queue without needing that lock.
func TestPromiseSettler_listenerEmptiesQueueWhileLockIsHeld(t *testing.T) {
	settled := units.FloatEthToBigIntWei(100)
	promise := crypto.Promise{Amount: new(big.Int).Add(settled, units.FloatEthToBigIntWei(21)), Fee: big.NewInt(5000), R: make([]byte, 32)}

	settler := hermesPromiseSettler{
		currentState: map[identity.Identity]settlementState{
			mockID: {registered: true, settleInProgress: map[common.Address]struct{}{}},
		},
		transactor: &mockTransactor{
			feesToReturn: registry.FeesResponse{Fee: big.NewInt(5000)},
			settleError:  errors.New("example failure"),
		},
		hermesCallerFactory:     (&mockHermesCallerFactory{}).Get,
		hermesURLGetter:         &mockHermesURLGetter{},
		bc:                      &mockProviderChannelStatusProvider{calculatedFees: big.NewInt(20000)},
		addressProvider:         newMockAddressProvider(),
		beneficiaryLocalStorage: newMockAddressStorage(),
		channelProvider: &mockHermesChannelProvider{channelToReturn: NewHermesChannel("1", mockID, hermesID,
			client.ProviderChannel{Stake: big.NewInt(0), Settled: settled}, HermesPromise{Promise: promise}, beneficiaryID)},
		config:      cfg,
		settleQueue: make(chan receivedPromise, 1),
		stop:        make(chan struct{}),
	}
	go settler.listenForSettlementRequests()
	defer close(settler.stop)

	settler.lock.Lock()
	defer settler.lock.Unlock()
	for i := 0; i < 5; i++ {
		select {
		case settler.settleQueue <- receivedPromise{provider: mockID, hermesID: hermesID, promise: promise, beneficiary: beneficiaryID}:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d was not accepted, the listener waits for the lock", i+1)
		}
	}
}
