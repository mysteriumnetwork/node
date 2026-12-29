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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/identity/registry"
	"github.com/mysteriumnetwork/node/requests"
	"github.com/mysteriumnetwork/node/session/pingpong/event"
	"github.com/mysteriumnetwork/payments/client"
)

var (
	testConsumer = identity.FromAddress("0x000000001")
	testHermes   = common.Address{}

	// A gateway in front of an unavailable Hermes answers with a page that is not JSON.
	errHermesDown = fmt.Errorf("could not unmarshal error body: %w", &json.SyntaxError{})
)

// fakeHermes answers with err or, if that is nil, with info.
type fakeHermes struct {
	lock  sync.Mutex
	info  HermesUserInfo
	err   error
	block chan struct{}
	calls int
}

func (h *fakeHermes) GetConsumerData(int64, string, time.Duration) (HermesUserInfo, error) {
	h.lock.Lock()
	h.calls++
	info, err, block := h.info, h.err, h.block
	h.lock.Unlock()

	if block != nil {
		<-block
	}
	return info, err
}

func (h *fakeHermes) answer(info HermesUserInfo, err error) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.info, h.err = info, err
}

func (h *fakeHermes) callCount() int {
	h.lock.Lock()
	defer h.lock.Unlock()
	return h.calls
}

func newGrandTotalTestTracker(t *testing.T, hermes consumerInfoGetter) (*ConsumerBalanceTracker, *ConsumerTotalsStorage, eventbus.EventBus) {
	bus := eventbus.New()
	totals := NewConsumerTotalsStorage(bus)
	chain := &mockConsumerBalanceChecker{
		channelToReturn: client.ConsumerChannel{
			Balance: big.NewInt(1000),
			Settled: big.NewInt(0),
		},
	}

	tracker := NewConsumerBalanceTracker(bus, chain, totals, hermes, &mockTransactor{}, registeredIdentities{}, &mockAddressProvider{}, &mockBlockchainInfoProvider{}, defaultCfg)
	tracker.newGrandTotalBackOff = func() backoff.BackOff {
		return backoff.NewConstantBackOff(5 * time.Millisecond)
	}
	t.Cleanup(tracker.Stop)

	return tracker, totals, bus
}

type registeredIdentities struct{}

func (registeredIdentities) GetRegistrationStatus(int64, identity.Identity) (registry.RegistrationStatus, error) {
	return registry.Registered, nil
}

func assertGrandTotalUnknown(t *testing.T, totals *ConsumerTotalsStorage) {
	t.Helper()
	_, err := totals.Get(1, testConsumer, testHermes)
	assert.ErrorIs(t, err, ErrNotFound)
}

func assertGrandTotal(t *testing.T, totals *ConsumerTotalsStorage, expected int64) {
	t.Helper()
	total, err := totals.Get(1, testConsumer, testHermes)
	assert.NoError(t, err)
	assert.Equal(t, big.NewInt(expected).String(), total.String())
}

var hermesAnswers = []struct {
	name            string
	info            HermesUserInfo
	err             error
	expectedTotal   int64
	expectedBalance int64
}{
	{
		name:            "on-chain identity",
		info:            HermesUserInfo{Settled: big.NewInt(0), LatestPromise: LatestPromise{Amount: big.NewInt(300)}},
		expectedTotal:   300,
		expectedBalance: 700,
	},
	{
		name:            "off-chain identity",
		info:            HermesUserInfo{IsOffchain: true, Balance: big.NewInt(500), Settled: big.NewInt(300), LatestPromise: LatestPromise{Amount: big.NewInt(300)}},
		expectedTotal:   300,
		expectedBalance: 500,
	},
	{
		name:            "no promise yet, unknown to Hermes",
		err:             fmt.Errorf("could not request consumer data from hermes: %w", ErrHermesNotFound),
		expectedTotal:   0,
		expectedBalance: 1000,
	},
	{
		name:            "no promise yet, unknown to Hermes on this chain",
		err:             fmt.Errorf("%w: 1", errHermesNoChainData),
		expectedTotal:   0,
		expectedBalance: 1000,
	},
	{
		name:            "no promise yet, known to Hermes",
		info:            HermesUserInfo{Settled: big.NewInt(0)},
		expectedTotal:   0,
		expectedBalance: 1000,
	},
}

func TestGrandTotal_HermesDownAtUnlock(t *testing.T) {
	for _, tt := range hermesAnswers {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{err: errHermesDown}
			tracker, totals, bus := newGrandTotalTestTracker(t, hermes)
			assert.NoError(t, tracker.Subscribe(bus))

			bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})

			assert.Eventually(t, func() bool { return hermes.callCount() > 5 }, defaultWaitTime, time.Millisecond)
			assertGrandTotalUnknown(t, totals)

			hermes.answer(tt.info, tt.err)

			assert.Eventually(t, func() bool {
				_, err := totals.Get(1, testConsumer, testHermes)
				return err == nil && tracker.GetBalance(1, testConsumer).Int64() == tt.expectedBalance
			}, defaultWaitTime, time.Millisecond)
			assertGrandTotal(t, totals, tt.expectedTotal)
		})
	}
}

func TestGrandTotal_StopsRetryingWhenNodeStops(t *testing.T) {
	hermes := &fakeHermes{err: errHermesDown}
	tracker, totals, _ := newGrandTotalTestTracker(t, hermes)

	done := make(chan error, 1)
	go func() { done <- tracker.recoverGrandTotalPromised(1, testConsumer) }()
	assert.Eventually(t, func() bool { return hermes.callCount() > 1 }, defaultWaitTime, time.Millisecond)

	tracker.Stop()

	// The error depends on what the retry was doing when the node stopped.
	err := waitForResult(done)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, errStillRunning)
	assertGrandTotalUnknown(t, totals)
}

func TestGrandTotal_IgnoresAnswerAfterStop(t *testing.T) {
	hermes := &fakeHermes{info: hermesAnswers[0].info, block: make(chan struct{})}
	tracker, totals, _ := newGrandTotalTestTracker(t, hermes)

	done := make(chan error, 1)
	go func() { done <- tracker.fetchGrandTotal(1, testConsumer, testHermes) }()
	assert.Eventually(t, func() bool { return hermes.callCount() == 1 }, defaultWaitTime, time.Millisecond)

	tracker.Stop()
	close(hermes.block)

	assert.ErrorIs(t, waitForResult(done), errTrackerStopped)
	assertGrandTotalUnknown(t, totals)
}

func TestConsumerBalanceTracker_StopEndsBalanceUpdate(t *testing.T) {
	newTracker := func(t *testing.T, hermes *fakeHermes) (*ConsumerBalanceTracker, *fakeChain) {
		tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
		chain := &fakeChain{}
		chain.balance.Store(1000)
		tracker.consumerBalanceChecker = chain
		assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(100)))
		return tracker, chain
	}
	assertNoBalance := func(t *testing.T, tracker *ConsumerBalanceTracker) {
		_, ok := tracker.getBalance(1, testConsumer)
		assert.False(t, ok, "the balance has changed after the stop")
	}

	for _, tt := range hermesAnswers {
		t.Run("while asking Hermes, "+tt.name, func(t *testing.T) {
			hermes := &fakeHermes{info: tt.info, err: tt.err, block: make(chan struct{})}
			tracker, chain := newTracker(t, hermes)
			done := make(chan error, 1)
			go func() {
				tracker.ForceBalanceUpdate(1, testConsumer)
				done <- nil
			}()
			assert.Eventually(t, func() bool { return hermes.callCount() == 1 }, defaultWaitTime, time.Millisecond)

			tracker.Stop()
			close(hermes.block)

			assert.NoError(t, waitForResult(done))
			assertNoBalance(t, tracker)
			assert.Zero(t, chain.calls.Load())
		})
	}

	t.Run("while asking the blockchain", func(t *testing.T) {
		tracker, chain := newTracker(t, &fakeHermes{info: hermesAnswers[0].info})
		chain.onCall = tracker.Stop

		tracker.ForceBalanceUpdate(1, testConsumer)

		assert.EqualValues(t, 1, chain.calls.Load())
		assertNoBalance(t, tracker)
	})

	t.Run("before it starts", func(t *testing.T) {
		hermes := &fakeHermes{info: hermesAnswers[0].info}
		tracker, chain := newTracker(t, hermes)
		tracker.Stop()

		tracker.ForceBalanceUpdate(1, testConsumer)

		assertNoBalance(t, tracker)
		assert.Zero(t, hermes.callCount())
		assert.Zero(t, chain.calls.Load())
	})
}

func TestConsumerBalanceTracker_StopEndsRestartedSync(t *testing.T) {
	tracker, _, _ := newGrandTotalTestTracker(t, &fakeHermes{})
	tracker.startJob(1, testConsumer, time.Hour, time.Hour)
	tracker.startJob(1, testConsumer, time.Hour, time.Hour)

	tracker.Stop()

	job := tracker.balanceSyncer.jobs[tracker.formJobSyncKey(1, testConsumer, time.Hour, time.Hour)]
	select {
	case <-job.Done():
	case <-time.After(defaultWaitTime):
		t.Error("the sync is still running")
	}
}

func TestGrandTotal_UnlockRefreshesKnownTotal(t *testing.T) {
	for _, tt := range []struct {
		name            string
		known, expected int64
	}{
		{name: "raises it if more was promised elsewhere", known: 200, expected: 300},
		{name: "never lowers it", known: 400, expected: 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{err: errHermesDown}
			tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
			assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(tt.known)))

			done := make(chan error, 1)
			go func() { done <- tracker.recoverGrandTotalPromised(1, testConsumer) }()
			assert.Eventually(t, func() bool { return hermes.callCount() > 2 }, defaultWaitTime, time.Millisecond)

			// The known total can be used until Hermes is back.
			assert.NoError(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes))
			assertGrandTotal(t, totals, tt.known)

			hermes.answer(hermesAnswers[0].info, nil)
			assert.NoError(t, waitForResult(done))
			assertGrandTotal(t, totals, tt.expected)
		})
	}
}

func TestGrandTotal_UnlockDoesNotUseCachedAnswer(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		answer string
	}{
		{name: "unknown to Hermes", status: http.StatusBadRequest, answer: `{"cause": "resource not found"}`},
		{name: "unknown to Hermes on this chain", status: http.StatusOK, answer: `{"2": {}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var promisedElsewhere atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if promisedElsewhere.Load() {
					_, _ = w.Write([]byte(mockConsumerDataResponse))
					return
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.answer))
			}))
			defer server.Close()

			consumer := identity.FromAddress("0x74CbcbBfEd45D7836D270068116440521033EDc7")
			tracker, totals, _ := newGrandTotalTestTracker(t, NewHermesCaller(requests.NewHTTPClient("0.0.0.0", time.Second), server.URL))
			tracker.ForceBalanceUpdate(1, consumer)
			total, err := totals.Get(1, consumer, testHermes)
			assert.NoError(t, err)
			assert.Zero(t, total.Sign())

			promisedElsewhere.Store(true)
			tracker.handleUnlockEvent(identity.AppEventIdentityUnlock{ChainID: 1, ID: consumer})

			total, err = totals.Get(1, consumer, testHermes)
			assert.NoError(t, err)
			assert.EqualValues(t, 1077, total.Int64())
		})
	}
}

func TestGrandTotal_RetryEndsWhenConnectLoadsTotal(t *testing.T) {
	hermes := &fakeHermes{err: errHermesDown}
	tracker, _, _ := newGrandTotalTestTracker(t, hermes)
	retry := make(chan struct{})
	tracker.newGrandTotalBackOff = func() backoff.BackOff { return &gatedBackOff{gate: retry} }

	done := make(chan error, 1)
	go func() { done <- tracker.recoverGrandTotalPromised(1, testConsumer) }()
	assert.Eventually(t, func() bool { return hermes.callCount() == 1 }, defaultWaitTime, time.Millisecond)

	hermes.answer(hermesAnswers[0].info, nil)
	assert.Eventually(t, func() bool {
		return tracker.EnsureGrandTotal(1, testConsumer, testHermes) == nil
	}, defaultWaitTime, time.Millisecond)
	calls := hermes.callCount()

	close(retry)
	assert.NoError(t, waitForResult(done))
	assert.Equal(t, calls, hermes.callCount())
}

func TestGrandTotal_UnregisteredBalanceDoesNotWaitForHermes(t *testing.T) {
	hermes := &fakeHermes{err: errHermesDown}
	tracker, totals, bus := newGrandTotalTestTracker(t, hermes)
	tracker.registry = &mockRegistrationStatusProvider{}
	tracker.consumerBalanceChecker = &mockConsumerBalanceChecker{
		errToReturn:         errors.New("no contract deployed"),
		mystBalanceToReturn: big.NewInt(50),
	}
	assert.NoError(t, tracker.Subscribe(bus))

	bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})

	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == 50 }, defaultWaitTime, time.Millisecond)
	assertGrandTotalUnknown(t, totals)
}

func TestGrandTotal_RegistrationEndsWhileHermesIsDown(t *testing.T) {
	// More than one gwei. Otherwise, a connect would update the balance anyway.
	bounty, channel := big.NewInt(1e15), big.NewInt(5e18)
	hermes := &fakeHermes{err: errHermesDown}
	tracker, _, bus := newGrandTotalTestTracker(t, hermes)
	status := &changingRegistration{}
	status.Store(int64(registry.InProgress))
	tracker.registry = status
	tracker.transactorRegistrationStatusProvider = &mockTransactor{statusToReturn: registry.TransactorStatusResponse{
		Status:       registry.TransactorRegistrationEntryStatusCreated,
		BountyAmount: bounty,
		ChainID:      1,
	}}
	tracker.consumerBalanceChecker = &mockConsumerBalanceChecker{channelToReturn: client.ConsumerChannel{Balance: channel, Settled: new(big.Int)}}
	tracker.cfg.LongSync.Interval = time.Hour
	assert.NoError(t, tracker.Subscribe(bus))

	bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})
	assert.Eventually(t, func() bool {
		return tracker.GetBalance(1, testConsumer).Cmp(bounty) == 0 && hermes.callCount() > 2
	}, defaultWaitTime, time.Millisecond)

	status.Store(int64(registry.Registered))
	tracker.handleRegistrationEvent(registry.AppEventIdentityRegistration{ChainID: 1, ID: testConsumer, Status: registry.Registered})

	hermes.answer(HermesUserInfo{}, ErrHermesNotFound)
	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Cmp(channel) == 0 }, defaultWaitTime, time.Millisecond)
}

type changingRegistration struct{ atomic.Int64 }

func (r *changingRegistration) GetRegistrationStatus(int64, identity.Identity) (registry.RegistrationStatus, error) {
	return registry.RegistrationStatus(r.Load()), nil
}

func TestGrandTotal_TracksTopUpsAfterLateRecovery(t *testing.T) {
	hermes := &fakeHermes{err: errHermesDown}
	tracker, _, bus := newGrandTotalTestTracker(t, hermes)
	chain := &fakeChain{}
	chain.balance.Store(1000)
	tracker.consumerBalanceChecker = chain
	tracker.cfg.LongSync.Interval = 5 * time.Millisecond
	assert.NoError(t, tracker.Subscribe(bus))

	bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})
	assert.Eventually(t, func() bool { return hermes.callCount() > 2 }, defaultWaitTime, time.Millisecond)
	hermes.answer(hermesAnswers[0].info, nil)
	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == 700 }, defaultWaitTime, time.Millisecond)

	// The unlock and the new total start a few balance updates. Later ones come from the periodic sync.
	calls := chain.calls.Load()
	assert.Eventually(t, func() bool { return chain.calls.Load() > calls+5 }, defaultWaitTime, time.Millisecond)
	chain.balance.Store(2000)
	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == 1700 }, defaultWaitTime, time.Millisecond)
}

func TestGrandTotal_KnownTotalKeepsTrackingTopUps(t *testing.T) {
	hermes := &fakeHermes{err: errHermesDown}
	tracker, totals, bus := newGrandTotalTestTracker(t, hermes)
	chain := &fakeChain{}
	chain.balance.Store(1000)
	tracker.consumerBalanceChecker = chain
	tracker.cfg.LongSync.Interval = 5 * time.Millisecond
	assert.NoError(t, tracker.Subscribe(bus))

	// The new total starts a balance update of its own.
	assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(300)))
	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == 700 }, defaultWaitTime, time.Millisecond)

	bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})
	assert.Eventually(t, func() bool { return hermes.callCount() > 5 }, defaultWaitTime, time.Millisecond)

	// Hermes is still down, so only the periodic sync can find the top-up.
	chain.balance.Store(2000)
	assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == 1700 }, defaultWaitTime, time.Millisecond)
}

// fakeChain has a channel with a balance that can change.
type fakeChain struct {
	balance atomic.Int64
	calls   atomic.Int64
	onCall  func()
}

func (c *fakeChain) GetConsumerChannel(int64, common.Address, common.Address) (client.ConsumerChannel, error) {
	c.calls.Add(1)
	if c.onCall != nil {
		c.onCall()
	}
	return client.ConsumerChannel{Balance: big.NewInt(c.balance.Load()), Settled: big.NewInt(0)}, nil
}

func (c *fakeChain) GetMystBalance(int64, common.Address, common.Address) (*big.Int, error) {
	return big.NewInt(c.balance.Load()), nil
}

var errStillRunning = errors.New("still running")

func waitForResult(done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(defaultWaitTime):
		return errStillRunning
	}
}

func TestGrandTotal_BackOff(t *testing.T) {
	tracker := NewConsumerBalanceTracker(eventbus.New(), nil, nil, nil, nil, nil, nil, nil, defaultCfg)
	b := tracker.newGrandTotalBackOff().(*backoff.ExponentialBackOff)
	other := tracker.newGrandTotalBackOff()
	// The retry starts with this too.
	b.Reset()
	other.Reset()
	b.Clock = nextDayClock{}

	pauses := make([]time.Duration, 1000)
	samePauses := 0
	for i := range pauses {
		pauses[i] = b.NextBackOff()
		assert.Greater(t, pauses[i], time.Duration(0), "gave up")
		assert.LessOrEqual(t, pauses[i], 3*time.Minute)
		if pauses[i] == other.NextBackOff() {
			samePauses++
		}
	}

	assert.GreaterOrEqual(t, pauses[0], time.Second)
	assert.LessOrEqual(t, pauses[0], 3*time.Second)
	assert.GreaterOrEqual(t, pauses[20], time.Minute, "the pause does not grow")
	assert.Less(t, samePauses, 10, "the pauses are not randomized")
}

type nextDayClock struct{}

func (nextDayClock) Now() time.Time { return time.Now().Add(24 * time.Hour) }

func TestGrandTotal_ForceBalanceUpdate(t *testing.T) {
	for _, tt := range hermesAnswers {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{err: errHermesDown}
			tracker, totals, _ := newGrandTotalTestTracker(t, hermes)

			// Without the total, nobody knows how much of the channel balance is left.
			assert.Zero(t, tracker.ForceBalanceUpdate(1, testConsumer).Int64())
			assert.Zero(t, tracker.GetBalance(1, testConsumer).Int64())
			assertGrandTotalUnknown(t, totals)

			hermes.answer(tt.info, tt.err)

			assert.Equal(t, tt.expectedBalance, tracker.ForceBalanceUpdate(1, testConsumer).Int64())
			assertGrandTotal(t, totals, tt.expectedTotal)
		})
	}
}

func TestGrandTotal_ForceBalanceUpdateKeepsKnownTotal(t *testing.T) {
	hermes := &fakeHermes{info: hermesAnswers[0].info}
	tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
	assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(400)))

	// Hermes can be behind: the latest promise may still be on its way.
	assert.Equal(t, int64(600), tracker.ForceBalanceUpdate(1, testConsumer).Int64())
	assertGrandTotal(t, totals, 400)
}

func TestGrandTotal_ForceBalanceUpdateRaisesKnownTotal(t *testing.T) {
	for _, tt := range hermesAnswers[:2] {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{err: ErrHermesNotFound}
			tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
			tracker.ForceBalanceUpdate(1, testConsumer)
			assertGrandTotal(t, totals, 0)

			hermes.answer(tt.info, nil)
			assert.Equal(t, tt.expectedBalance, tracker.ForceBalanceUpdate(1, testConsumer).Int64())
			assertGrandTotal(t, totals, tt.expectedTotal)
		})
	}
}

func TestConsumerBalanceTracker_OffchainBalance(t *testing.T) {
	// The balance that Hermes reports does not contain the 300 that it knows to be promised.
	for _, tt := range []struct {
		name                     string
		settled, known, expected int64
	}{
		{name: "everything settled", settled: 300, known: 300, expected: 500},
		{name: "promise on its way to Hermes", settled: 300, known: 400, expected: 400},
		{name: "unsettled promise is not subtracted twice", settled: 100, known: 300, expected: 500},
		{name: "both", settled: 100, known: 400, expected: 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{info: HermesUserInfo{
				IsOffchain:    true,
				Balance:       big.NewInt(500),
				Settled:       big.NewInt(tt.settled),
				LatestPromise: LatestPromise{Amount: big.NewInt(300)},
			}}
			tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
			assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(tt.known)))

			assert.Equal(t, tt.expected, tracker.ForceBalanceUpdate(1, testConsumer).Int64())
			assert.Equal(t, tt.expected, tracker.GetBalance(1, testConsumer).Int64())

			// Without Hermes, it is the last known balance.
			hermes.answer(HermesUserInfo{}, errHermesDown)
			assert.Equal(t, tt.expected, tracker.ForceBalanceUpdate(1, testConsumer).Int64())
		})
	}
}

func TestConsumerBalanceTracker_OlderTotalDoesNotReplaceNewerOne(t *testing.T) {
	totalChanged := func(total int64) event.AppEventGrandTotalChanged {
		return event.AppEventGrandTotalChanged{ChainID: 1, ConsumerID: testConsumer, HermesID: testHermes, Current: big.NewInt(total)}
	}

	t.Run("delayed event", func(t *testing.T) {
		tracker, _, _ := newGrandTotalTestTracker(t, &fakeHermes{info: hermesAnswers[0].info})
		assert.EqualValues(t, 700, tracker.ForceBalanceUpdate(1, testConsumer).Int64())

		tracker.handleGrandTotalChanged(totalChanged(115))
		assert.EqualValues(t, 700, tracker.GetBalance(1, testConsumer).Int64())

		tracker.handleGrandTotalChanged(totalChanged(400))
		assert.EqualValues(t, 600, tracker.GetBalance(1, testConsumer).Int64())
	})

	// Without this, an off-chain balance is always expired and every payment updates it.
	config.Current.SetDefault(config.FlagOffchainBalanceExpiration.Name, config.FlagOffchainBalanceExpiration.Value)
	defer config.Current.SetDefault(config.FlagOffchainBalanceExpiration.Name, time.Duration(0))

	for _, tt := range hermesAnswers[:2] {
		t.Run("payment during a balance update, "+tt.name, func(t *testing.T) {
			tracker, totals, _ := newGrandTotalTestTracker(t, &fakeHermes{info: tt.info})
			assert.Equal(t, tt.expectedBalance, tracker.ForceBalanceUpdate(1, testConsumer).Int64())

			// Every time the update has read the total, somebody pays.
			total := tt.expectedTotal
			tracker.consumerGrandTotalsStorage = &hookedTotals{consumerTotalsStorage: totals, afterGet: func() {
				total += 15
				assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(total)))
				tracker.handleGrandTotalChanged(totalChanged(total))
			}}

			updated := tracker.ForceBalanceUpdate(1, testConsumer).Int64()

			assert.Greater(t, total, tt.expectedTotal)
			assert.Equal(t, tt.expectedBalance-(total-tt.expectedTotal), updated)
			assert.Equal(t, updated, tracker.GetBalance(1, testConsumer).Int64())
		})
	}
}

type hookedTotals struct {
	consumerTotalsStorage
	afterGet func()
}

func (h *hookedTotals) Get(chainID int64, id identity.Identity, hermesID common.Address) (*big.Int, error) {
	defer h.afterGet()
	return h.consumerTotalsStorage.Get(chainID, id, hermesID)
}

func TestConsumerBalanceTracker_ParallelPaymentsAndTopUps(t *testing.T) {
	const rounds, payments = 100, 5
	for round := 0; round < rounds; round++ {
		tracker, totals, bus := newGrandTotalTestTracker(t, &fakeHermes{info: hermesAnswers[0].info})
		chain := &fakeChain{}
		chain.balance.Store(1000)
		tracker.consumerBalanceChecker = chain
		tracker.ForceBalanceUpdate(1, testConsumer)
		assert.NoError(t, tracker.Subscribe(bus))

		var wg sync.WaitGroup
		for i := 1; i <= payments; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				assert.NoError(t, totals.Store(1, testConsumer, testHermes, big.NewInt(300+int64(i)*15)))
			}()
		}
		chain.balance.Store(2000)
		tracker.ForceBalanceUpdate(1, testConsumer)
		wg.Wait()

		expected := int64(2000 - 300 - payments*15)
		if !assert.Eventually(t, func() bool { return tracker.GetBalance(1, testConsumer).Int64() == expected }, defaultWaitTime, time.Millisecond) {
			return
		}
		// Events that are still on their way must not change it any more.
		time.Sleep(time.Millisecond)
		assert.Equal(t, expected, tracker.GetBalance(1, testConsumer).Int64())
	}
}

func TestEnsureGrandTotal(t *testing.T) {
	for _, tt := range hermesAnswers {
		t.Run(tt.name, func(t *testing.T) {
			hermes := &fakeHermes{err: errHermesDown}
			tracker, totals, _ := newGrandTotalTestTracker(t, hermes)

			assert.ErrorIs(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes), errHermesDown)
			assertGrandTotalUnknown(t, totals)

			hermes.answer(tt.info, tt.err)
			assert.NoError(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes))
			assertGrandTotal(t, totals, tt.expectedTotal)

			// Hermes is not needed once the total is known.
			hermes.answer(HermesUserInfo{}, errHermesDown)
			assert.NoError(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes))
			assertGrandTotal(t, totals, tt.expectedTotal)
		})
	}

	t.Run("rejects a Hermes that is not active", func(t *testing.T) {
		hermes := &fakeHermes{}
		tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
		other := common.HexToAddress("0x2")

		assert.ErrorContains(t, tracker.EnsureGrandTotal(1, testConsumer, other), "not the active one")
		_, err := totals.Get(1, testConsumer, other)
		assert.ErrorIs(t, err, ErrNotFound)
		assert.Zero(t, hermes.callCount())
	})
}

func TestEnsureGrandTotal_DoesNotWaitForBackgroundLoads(t *testing.T) {
	hanging := make(chan struct{})
	defer close(hanging)
	var hung atomic.Int64
	hermes := consumerInfoFunc(func(id string) (HermesUserInfo, error) {
		if id != testConsumer.Address {
			hung.Add(1)
			<-hanging
		}
		return hermesAnswers[0].info, nil
	})
	tracker, totals, bus := newGrandTotalTestTracker(t, hermes)
	assert.NoError(t, tracker.Subscribe(bus))
	for i := 1; i <= 2*maxGrandTotalLoads; i++ {
		bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: identity.FromAddress(fmt.Sprintf("0x%040x", i))})
	}
	assert.Eventually(t, func() bool { return hung.Load() == maxGrandTotalLoads }, defaultWaitTime, time.Millisecond)

	// The load after the unlock of this identity has to wait, the connect has not.
	bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: testConsumer})
	time.Sleep(20 * time.Millisecond)
	assertGrandTotalUnknown(t, totals)

	done := make(chan error, 1)
	go func() { done <- tracker.EnsureGrandTotal(1, testConsumer, testHermes) }()
	assert.NoError(t, waitForResult(done))
	assertGrandTotal(t, totals, 300)
}

type consumerInfoFunc func(id string) (HermesUserInfo, error)

func (f consumerInfoFunc) GetConsumerData(_ int64, id string, _ time.Duration) (HermesUserInfo, error) {
	return f(id)
}

func TestEnsureGrandTotal_GivesUpIfHermesHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hermes := &fakeHermes{block: make(chan struct{})}
		defer close(hermes.block)
		tracker, _, _ := newGrandTotalTestTracker(t, hermes)

		start := time.Now()
		assert.ErrorIs(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes), context.DeadlineExceeded)
		assert.Equal(t, 10*time.Second, time.Since(start))
	})
}

func TestEnsureGrandTotal_DoesNotAskHermesAfterStop(t *testing.T) {
	hermes := &fakeHermes{info: hermesAnswers[0].info}
	tracker, totals, _ := newGrandTotalTestTracker(t, hermes)
	tracker.Stop()

	assert.ErrorIs(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes), errTrackerStopped)
	assertGrandTotalUnknown(t, totals)
	assert.Zero(t, hermes.callCount())
}

func TestEnsureGrandTotal_ReadableErrorIfAnswerIsEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	tracker, totals, _ := newGrandTotalTestTracker(t, NewHermesCaller(requests.NewHTTPClient("0.0.0.0", time.Second), server.URL))

	err := tracker.EnsureGrandTotal(1, testConsumer, testHermes)

	assert.EqualError(t, err, "could not request consumer data from hermes: Unknown error, HTTP status 503")
	assertGrandTotalUnknown(t, totals)
}

func TestGrandTotal_CallersShareOneRequest(t *testing.T) {
	hermes := &fakeHermes{info: hermesAnswers[0].info, block: make(chan struct{})}
	tracker, totals, _ := newGrandTotalTestTracker(t, hermes)

	// A caller that stops waiting does not cancel the request.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, tracker.loadGrandTotal(ctx, 1, testConsumer, testHermes), context.DeadlineExceeded)
	assertGrandTotalUnknown(t, totals)

	var callers sync.WaitGroup
	for i := 0; i < 50; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			assert.NoError(t, tracker.EnsureGrandTotal(1, testConsumer, testHermes))
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(hermes.block)
	callers.Wait()

	assertGrandTotal(t, totals, 300)
	assert.Equal(t, 1, hermes.callCount())
}

func TestGrandTotal_NoRequestBurstWhenManyIdentitiesUnlock(t *testing.T) {
	t.Run("unknown to Hermes", func(t *testing.T) {
		testManyIdentitiesUnlock(t, http.StatusBadRequest, `{"cause": "resource not found"}`)
	})
	t.Run("unknown to Hermes on this chain", func(t *testing.T) {
		testManyIdentitiesUnlock(t, http.StatusOK, `{"2": {}}`)
	})
}

func testManyIdentitiesUnlock(t *testing.T, status int, answer string) {
	const identities = 300

	var requestCount, inFlight, maxInFlight, answers atomic.Int64
	var down atomic.Bool
	down.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := inFlight.Add(1)
		defer inFlight.Add(-1)
		for seen := maxInFlight.Load(); current > seen && !maxInFlight.CompareAndSwap(seen, current); seen = maxInFlight.Load() {
		}

		requestCount.Add(1)
		time.Sleep(time.Millisecond)
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>"))
			return
		}
		answers.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()

	tracker, totals, bus := newGrandTotalTestTracker(t, NewHermesCaller(requests.NewHTTPClient("0.0.0.0", 5*time.Second), server.URL))
	// One retry per identity, which starts only after Hermes is back.
	retry := make(chan struct{})
	tracker.newGrandTotalBackOff = func() backoff.BackOff { return &gatedBackOff{gate: retry} }
	assert.NoError(t, tracker.Subscribe(bus))

	for i := 1; i <= identities; i++ {
		bus.Publish(identity.AppTopicIdentityUnlock, identity.AppEventIdentityUnlock{ChainID: 1, ID: identity.FromAddress(fmt.Sprintf("0x%040x", i))})
	}

	assert.Eventually(t, func() bool { return requestCount.Load() == identities }, 10*defaultWaitTime, time.Millisecond)
	down.Store(false)
	close(retry)

	assert.Eventually(t, func() bool {
		for i := 1; i <= identities; i++ {
			if _, err := totals.Get(1, identity.FromAddress(fmt.Sprintf("0x%040x", i)), testHermes); err != nil {
				return false
			}
		}
		return true
	}, 10*defaultWaitTime, 10*time.Millisecond)

	// The balance updates that follow have to use the same answer.
	assert.Never(t, func() bool { return answers.Load() > identities }, 300*time.Millisecond, 10*time.Millisecond, "one request per identity is enough")
	assert.EqualValues(t, identities, answers.Load())
	assert.LessOrEqual(t, maxInFlight.Load(), int64(maxGrandTotalLoads))
}

// gatedBackOff lets a retry start only after the gate is closed.
type gatedBackOff struct {
	gate chan struct{}
}

func (b *gatedBackOff) Reset() {}

func (b *gatedBackOff) NextBackOff() time.Duration {
	<-b.gate
	return time.Millisecond
}

func TestIsUnknownToHermes(t *testing.T) {
	answer := mockConsumerDataResponse
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answer))
	}))
	defer server.Close()
	caller := NewHermesCaller(requests.NewHTTPClient("0.0.0.0", time.Second), server.URL)

	_, err := caller.GetConsumerData(defaultChainID+1, "0x74CbcbBfEd45D7836D270068116440521033EDc7", -1)
	assert.True(t, isUnknownToHermes(err), "Hermes answered without this chain: %v", err)

	for _, answer = range []string{"null", "{}"} {
		_, err = caller.GetConsumerData(defaultChainID, "0x74CbcbBfEd45D7836D270068116440521033EDc7", -1)
		assert.Error(t, err)
		assert.False(t, isUnknownToHermes(err), "%s tells nothing about the consumer: %v", answer, err)
	}

	assert.False(t, isUnknownToHermes(nil))
	assert.False(t, isUnknownToHermes(errHermesDown))
	assert.False(t, isUnknownToHermes(ErrHermesInternal))
	assert.False(t, isUnknownToHermes(errors.New("connection refused")))
}
