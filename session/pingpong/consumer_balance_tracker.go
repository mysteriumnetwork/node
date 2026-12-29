/*
 * Copyright (C) 2021 The "MysteriumNetwork/node" Authors.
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
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/ethereum/go-ethereum/common"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/singleflight"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/identity/registry"
	pevent "github.com/mysteriumnetwork/node/pilvytis"
	"github.com/mysteriumnetwork/node/session/pingpong/event"
	"github.com/mysteriumnetwork/payments/client"
	"github.com/mysteriumnetwork/payments/units"
)

const (
	// maxGrandTotalLoads limits how many identities load their grand total at the same time
	// after an unlock, so that unlocking hundreds of them at once does not flood Hermes.
	maxGrandTotalLoads = 10

	// grandTotalLoadTimeout is how long EnsureGrandTotal waits for Hermes.
	grandTotalLoadTimeout = 10 * time.Second
)

type balanceKey string

func newBalanceKey(chainID int64, id identity.Identity) balanceKey {
	return balanceKey(fmt.Sprintf("%v_%v", id.Address, chainID))
}

type balances struct {
	sync.Mutex
	valuesMap map[balanceKey]ConsumerBalance
}

type transactorBounties struct {
	sync.Mutex
	valuesMap map[balanceKey]*big.Int
}

// ConsumerBalanceTracker keeps track of consumer balances.
// TODO: this needs to take into account the saved state.
type ConsumerBalanceTracker struct {
	balances           balances
	transactorBounties transactorBounties

	addressProvider                      addressProvider
	registry                             registrationStatusProvider
	consumerBalanceChecker               consumerBalanceChecker
	bus                                  eventbus.EventBus
	consumerGrandTotalsStorage           consumerTotalsStorage
	consumerInfoGetter                   consumerInfoGetter
	transactorRegistrationStatusProvider transactorRegistrationStatusProvider
	blockchainInfoProvider               blockchainInfoProvider
	stop                                 chan struct{}
	once                                 sync.Once

	fullBalanceUpdateThrottle map[string]struct{}
	fullBalanceUpdateLock     sync.Mutex
	balanceSyncer             *balanceSyncer

	grandTotalLoads      singleflight.Group
	grandTotalLoadSlots  chan struct{}
	newGrandTotalBackOff func() backoff.BackOff

	cfg ConsumerBalanceTrackerConfig
}

type transactorRegistrationStatusProvider interface {
	FetchRegistrationFees(chainID int64) (registry.FeesResponse, error)
	FetchRegistrationStatus(id string) ([]registry.TransactorStatusResponse, error)
}

type blockchainInfoProvider interface {
	GetConsumerChannelsHermes(chainID int64, channelAddress common.Address) (client.ConsumersHermes, error)
}

// PollConfig sets the interval and timeout for polling.
type PollConfig struct {
	Interval time.Duration
	Timeout  time.Duration
}

// ConsumerBalanceTrackerConfig represents the consumer balance tracker configuration.
type ConsumerBalanceTrackerConfig struct {
	FastSync PollConfig
	LongSync PollConfig
}

// NewConsumerBalanceTracker creates a new instance
func NewConsumerBalanceTracker(
	publisher eventbus.EventBus,
	consumerBalanceChecker consumerBalanceChecker,
	consumerGrandTotalsStorage consumerTotalsStorage,
	consumerInfoGetter consumerInfoGetter,
	transactorRegistrationStatusProvider transactorRegistrationStatusProvider,
	registry registrationStatusProvider,
	addressProvider addressProvider,
	blockchainInfoProvider blockchainInfoProvider,
	cfg ConsumerBalanceTrackerConfig,
) *ConsumerBalanceTracker {
	return &ConsumerBalanceTracker{
		balances:                             balances{valuesMap: make(map[balanceKey]ConsumerBalance)},
		transactorBounties:                   transactorBounties{valuesMap: make(map[balanceKey]*big.Int)},
		consumerBalanceChecker:               consumerBalanceChecker,
		bus:                                  publisher,
		consumerGrandTotalsStorage:           consumerGrandTotalsStorage,
		consumerInfoGetter:                   consumerInfoGetter,
		transactorRegistrationStatusProvider: transactorRegistrationStatusProvider,
		blockchainInfoProvider:               blockchainInfoProvider,
		registry:                             registry,
		addressProvider:                      addressProvider,
		stop:                                 make(chan struct{}),
		cfg:                                  cfg,
		fullBalanceUpdateThrottle:            make(map[string]struct{}),
		balanceSyncer:                        newBalanceSyncer(),
		grandTotalLoadSlots:                  make(chan struct{}, maxGrandTotalLoads),
		newGrandTotalBackOff:                 newGrandTotalBackOff,
	}
}

type consumerInfoGetter interface {
	GetConsumerData(chainID int64, id string, cacheDuration time.Duration) (HermesUserInfo, error)
}

type consumerBalanceChecker interface {
	GetConsumerChannel(chainID int64, addr common.Address, mystSCAddress common.Address) (client.ConsumerChannel, error)
	GetMystBalance(chainID int64, mystAddress, identity common.Address) (*big.Int, error)
}

var errBalanceNotOffchain = errors.New("balance is not offchain, can't use hermes to check")

var errTrackerStopped = errors.New("consumer balance tracker is stopped")

// Subscribe subscribes the consumer balance tracker to relevant events
func (cbt *ConsumerBalanceTracker) Subscribe(bus eventbus.Subscriber) error {
	err := bus.SubscribeAsync(registry.AppTopicIdentityRegistration, cbt.handleRegistrationEvent)
	if err != nil {
		return err
	}
	err = bus.SubscribeAsync(event.AppTopicGrandTotalChanged, cbt.handleGrandTotalChanged)
	if err != nil {
		return err
	}
	err = bus.SubscribeAsync(pevent.AppTopicOrderUpdated, cbt.handleOrderUpdatedEvent)
	if err != nil {
		return err
	}
	err = bus.SubscribeAsync(event.AppTopicSettlementComplete, cbt.handleSettlementComplete)
	if err != nil {
		return err
	}
	err = bus.SubscribeAsync(event.AppTopicWithdrawalRequested, cbt.handleWithdrawalRequested)
	if err != nil {
		return err
	}
	return bus.SubscribeAsync(identity.AppTopicIdentityUnlock, cbt.handleUnlockEvent)
}

// settlements increase balance on the chain they are settled on.
func (cbt *ConsumerBalanceTracker) handleSettlementComplete(ev event.AppEventSettlementComplete) {
	go cbt.aggressiveSync(ev.ChainID, ev.ProviderID, cbt.cfg.FastSync.Timeout, cbt.cfg.FastSync.Interval)
}

// withdrawals decrease balance on the from chain.
func (cbt *ConsumerBalanceTracker) handleWithdrawalRequested(ev event.AppEventWithdrawalRequested) {
	go cbt.aggressiveSync(ev.FromChain, ev.ProviderID, cbt.cfg.FastSync.Timeout, cbt.cfg.FastSync.Interval)
}

func (cbt *ConsumerBalanceTracker) handleOrderUpdatedEvent(ev pevent.AppEventOrderUpdated) {
	if !ev.Status.Paid() {
		return
	}

	go cbt.aggressiveSync(config.GetInt64(config.FlagChainID), identity.FromAddress(ev.IdentityAddress), cbt.cfg.FastSync.Timeout, cbt.cfg.FastSync.Interval)
}

// Performs a more aggresive type of sync on BC for the given identity on the given chain.
// Should be used after events that cause a state change on blockchain.
func (cbt *ConsumerBalanceTracker) aggressiveSync(chainID int64, id identity.Identity, timeout, frequency time.Duration) {
	b, ok := cbt.getBalance(chainID, id)
	if ok && b.IsOffchain {
		log.Info().Bool("is_offchain", b.IsOffchain).Msg("skipping aggresive sync")
		return
	}

	cbt.startJob(chainID, id, timeout, frequency)
}

func (cbt *ConsumerBalanceTracker) formJobSyncKey(chainID int64, id identity.Identity, timeout, frequency time.Duration) string {
	return fmt.Sprintf("%v%v%v%v", chainID, id.ToCommonAddress().Hex(), timeout, frequency)
}

// NeedsForceSync returns true if balance needs to be force synced.
func (cbt *ConsumerBalanceTracker) NeedsForceSync(chainID int64, id identity.Identity) bool {
	v, ok := cbt.getBalance(chainID, id)
	if !ok {
		return true
	}

	// Offchain balances expire after configured amount of time and need to be resynced.
	if v.OffchainNeedsSync() {
		return true
	}

	// Balance doesn't always go to 0 but connections can still fail.
	if v.BCBalance.Cmp(units.SingleGweiInWei()) < 0 {
		return true
	}

	return false
}

// GetBalance gets the current balance for given identity
func (cbt *ConsumerBalanceTracker) GetBalance(chainID int64, id identity.Identity) *big.Int {
	if v, ok := cbt.getBalance(chainID, id); ok {
		return v.GetBalance()
	}
	return new(big.Int)
}

func (cbt *ConsumerBalanceTracker) publishChangeEvent(id identity.Identity, before, after *big.Int) {
	if before == nil || after == nil || before.Cmp(after) == 0 || cbt.isStopped() {
		return
	}

	cbt.bus.Publish(event.AppTopicBalanceChanged, event.AppEventBalanceChanged{
		Identity: id,
		Previous: before,
		Current:  after,
	})
}

func (cbt *ConsumerBalanceTracker) handleUnlockEvent(data identity.AppEventIdentityUnlock) {
	status, err := cbt.registry.GetRegistrationStatus(data.ChainID, data.ID)
	if err != nil {
		log.Error().Err(err).Msg("Could not recover get registration status")
	}
	unregistered := err == nil && status == registry.Unregistered

	// ConsumerTotalsStorage.Store publishes GrandTotalChanged asynchronously.
	// Establish the transactor bounty first so that event cannot race with this
	// initialization and replace the in-progress balance with an unregistered
	// blockchain balance.
	if status == registry.InProgress {
		cbt.alignWithTransactor(data.ChainID, data.ID)
	}

	// The balance of an unregistered identity does not depend on Hermes, so do not wait for it.
	if unregistered {
		if _, err := cbt.updateUnregisteredBalance(data.ChainID, data.ID); err != nil {
			log.Error().Err(err).Msg("could not get unregistered balance")
		}
	}

	// Neither do top-ups, unless the grand total is needed to calculate the balance and still unknown.
	trackTopUpsNow := unregistered || cbt.isGrandTotalKnown(data.ChainID, data.ID)
	if trackTopUpsNow {
		go cbt.lifetimeBCSync(data.ChainID, data.ID)
	}

	// This takes as long as Hermes is unavailable. Other balances cannot be calculated without
	// the grand total, so updating them before that would only add requests to Hermes.
	err = cbt.recoverGrandTotalPromised(data.ChainID, data.ID)
	if err != nil {
		log.Error().Err(err).Msg("Could not recover Grand Total Promised")
		return
	}

	// The registration may have ended while waiting for Hermes. Its balance update has failed then.
	if status == registry.InProgress {
		status, err = cbt.registry.GetRegistrationStatus(data.ChainID, data.ID)
		if err != nil {
			log.Error().Err(err).Msg("Could not get registration status")
		}
	}

	if status != registry.InProgress {
		cbt.ForceBalanceUpdate(data.ChainID, data.ID)
	}

	if !trackTopUpsNow {
		go cbt.lifetimeBCSync(data.ChainID, data.ID)
	}
}

func (cbt *ConsumerBalanceTracker) handleGrandTotalChanged(ev event.AppEventGrandTotalChanged) {
	if _, ok := cbt.getBalance(ev.ChainID, ev.ConsumerID); !ok {
		cbt.ForceBalanceUpdate(ev.ChainID, ev.ConsumerID)
		return
	}

	cbt.updateGrandTotal(ev.ChainID, ev.ConsumerID, ev.Current)
}

func (cbt *ConsumerBalanceTracker) getUnregisteredChannelBalance(chainID int64, id identity.Identity) (*big.Int, error) {
	addr, err := cbt.addressProvider.GetActiveChannelAddress(chainID, id.ToCommonAddress())
	if err != nil {
		return new(big.Int), err
	}

	myst, err := cbt.addressProvider.GetMystAddress(chainID)
	if err != nil {
		return new(big.Int), err
	}

	balance, err := cbt.consumerBalanceChecker.GetMystBalance(chainID, myst, addr)
	if err != nil {
		return new(big.Int), err
	}
	return balance, nil
}

func (cbt *ConsumerBalanceTracker) lifetimeBCSync(chainID int64, id identity.Identity) {
	b, ok := cbt.getBalance(chainID, id)
	if ok && b.IsOffchain {
		log.Info().Bool("is_offchain", b.IsOffchain).Msg("skipping external channel top-up tracking")
		return
	}

	// 100 years should be close enough to never
	timeout := time.Hour * 24 * 365 * 100
	cbt.startJob(chainID, id, timeout, cbt.cfg.LongSync.Interval)
}

func (cbt *ConsumerBalanceTracker) startJob(chainID int64, id identity.Identity, timeout, frequency time.Duration) {
	// If the job was already running, this is its replacement, which has to be stopped as well.
	job, _ := cbt.balanceSyncer.PeriodiclySyncBalance(
		cbt.formJobSyncKey(chainID, id, timeout, frequency),
		func(stop <-chan struct{}) {
			cbt.periodicSync(stop, chainID, id, frequency)
		},
		timeout,
	)

	go func() {
		select {
		case <-cbt.stop:
			job.Stop()
			return
		case <-job.Done():
			return
		}
	}()
}

func (cbt *ConsumerBalanceTracker) periodicSync(stop <-chan struct{}, chainID int64, id identity.Identity, syncPeriod time.Duration) {
	for {
		select {
		case <-stop:
			return
		case <-time.After(syncPeriod):
			_ = cbt.ForceBalanceUpdate(chainID, id)
		}
	}
}

// alignWithHermes raises the grand total if Hermes knows about a higher one. If the identity is
// offchain, it also updates the balance and returns it.
func (cbt *ConsumerBalanceTracker) alignWithHermes(chainID int64, id identity.Identity) (*big.Int, error) {
	var boff backoff.BackOff
	eback := backoff.NewExponentialBackOff()
	eback.MaxElapsedTime = time.Second * 15
	eback.InitialInterval = time.Second * 1

	boff = backoff.WithMaxRetries(eback, 5)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	go func() {
		select {
		case <-cbt.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	boff = backoff.WithContext(boff, ctx)
	balance := cbt.GetBalance(chainID, id)
	alignBalance := func() error {
		consumer, err := cbt.getConsumerInfo(chainID, id, 5*time.Second)
		if err != nil {
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) {
				cancel()
				log.Err(err).Msg("hermes response is malformed JSON can't check if offchain")
				return err
			}

			return err
		}

		promised, grandTotal, err := cbt.raiseGrandTotal(consumer, chainID, id)
		if !consumer.IsOffchain {
			// Hermes is not needed for the balance of this identity. Cancel.
			cancel()
			if err != nil {
				log.Warn().Err(err).Msg("could not take over the promised amount from hermes")
			}
			return errBalanceNotOffchain
		}
		if err != nil {
			return err
		}

		previous, _ := cbt.getBalance(chainID, id)
		cbt.setChannelBalance(chainID, id, ConsumerBalance{
			BCBalance: consumer.Balance,
			// Hermes has already subtracted everything that it knows to be promised.
			BCSettled:          promised,
			GrandTotalPromised: grandTotal,
			IsOffchain:         true,
			LastOffchainSync:   time.Now().UTC(),
		})

		currentBalance, _ := cbt.getBalance(chainID, id)
		go cbt.publishChangeEvent(id, previous.GetBalance(), currentBalance.GetBalance())
		balance = currentBalance.GetBalance()
		return nil
	}

	err := backoff.Retry(alignBalance, boff)
	return balance, err
}

// ForceBalanceUpdateCached forces a balance update for the given identity only if the last call to this func was done no sooner than a minute ago.
func (cbt *ConsumerBalanceTracker) ForceBalanceUpdateCached(chainID int64, id identity.Identity) *big.Int {
	cbt.fullBalanceUpdateLock.Lock()
	defer cbt.fullBalanceUpdateLock.Unlock()

	key := getKeyForForceBalanceCache(chainID, id)
	_, ok := cbt.fullBalanceUpdateThrottle[key]
	if ok {
		return cbt.GetBalance(chainID, id)
	}

	currentBalance := cbt.ForceBalanceUpdate(chainID, id)
	cbt.fullBalanceUpdateThrottle[key] = struct{}{}

	go func() {
		select {
		case <-time.After(time.Minute):
			cbt.deleteCachedForceBalance(key)
		case <-cbt.stop:
			return
		}
	}()

	return currentBalance
}

func (cbt *ConsumerBalanceTracker) deleteCachedForceBalance(key string) {
	cbt.fullBalanceUpdateLock.Lock()
	defer cbt.fullBalanceUpdateLock.Unlock()

	delete(cbt.fullBalanceUpdateThrottle, key)
}

func getKeyForForceBalanceCache(chainID int64, id identity.Identity) string {
	return fmt.Sprintf("%v_%v", id.ToCommonAddress().Hex(), chainID)
}

// ForceBalanceUpdate forces a balance update and returns the updated balance
func (cbt *ConsumerBalanceTracker) ForceBalanceUpdate(chainID int64, id identity.Identity) *big.Int {
	fallback, ok := cbt.getBalance(chainID, id)
	if !ok {
		fallback.BCBalance = big.NewInt(0)
	}
	if cbt.isStopped() {
		return fallback.GetBalance()
	}

	addr, err := cbt.addressProvider.GetActiveChannelAddress(chainID, id.ToCommonAddress())
	if err != nil {
		log.Error().Err(err).Msg("Could not calculate channel address")
		return fallback.BCBalance
	}

	myst, err := cbt.addressProvider.GetMystAddress(chainID)
	if err != nil {
		log.Error().Err(err).Msg("could not get myst address")
		return new(big.Int)
	}

	balance, err := cbt.alignWithHermes(chainID, id)
	if err != nil {
		// The error does not tell this reliably: the retry may replace it.
		if cbt.isStopped() {
			return fallback.GetBalance()
		}
		if !errors.Is(err, errBalanceNotOffchain) {
			log.Error().Err(err).Msg("align with hermes failed with a critical error, offchain balance out of sync")
		}
		if !errors.Is(err, errBalanceNotOffchain) && fallback.IsOffchain {
			log.Warn().Msg("offchain sync failed but found a cache entry, will return that")
			return fallback.GetBalance()
		}
	} else {
		return balance
	}

	cc, err := cbt.consumerBalanceChecker.GetConsumerChannel(chainID, addr, myst)
	if err != nil {
		// This indicates we're not registered, check for transactor bounty first and then unregistered balance.
		log.Warn().Err(err).Msg("Could not get consumer channel")
		if client.IsErrConnectionFailed(err) {
			log.Debug().Msg("tried to get consumer channel and got a connection error, will return last known balance")
			return fallback.BCBalance
		}

		// If error was not for connection it indicates we're not registered, check for unregistered balance.
		unregisteredBalance, err := cbt.updateUnregisteredBalance(chainID, id)
		if err != nil {
			log.Error().Err(err).Msg("could not get unregistered balance")
			return fallback.BCBalance
		}
		return unregisteredBalance
	}

	grandTotal, err := cbt.grandTotalPromised(chainID, id)
	if err != nil {
		log.Error().Err(err).Msg("Could not get consumer grand total promised")
		return fallback.BCBalance
	}

	before := new(big.Int)
	if v, ok := cbt.getBalance(chainID, id); ok {
		before = v.GetBalance()
	}

	cbt.setChannelBalance(chainID, id, ConsumerBalance{
		BCBalance:          cc.Balance,
		BCSettled:          cc.Settled,
		GrandTotalPromised: grandTotal,
	})

	currentBalance, _ := cbt.getBalance(chainID, id)
	go cbt.publishChangeEvent(id, before, currentBalance.GetBalance())
	return currentBalance.GetBalance()
}

// updateUnregisteredBalance updates the balance of an identity that has no channel on the blockchain yet.
func (cbt *ConsumerBalanceTracker) updateUnregisteredBalance(chainID int64, id identity.Identity) (*big.Int, error) {
	// If registration is in progress, the balance is the bounty amount from the transactor.
	// If that is 0, it was set to the unregistered balance of the channel.
	balance, ok := cbt.getTransactorBounty(chainID, id)
	if !ok {
		var err error
		balance, err = cbt.getUnregisteredChannelBalance(chainID, id)
		if err != nil {
			return nil, err
		}
	}

	cbt.setBalance(chainID, id, ConsumerBalance{
		BCBalance:          balance,
		BCSettled:          new(big.Int),
		GrandTotalPromised: new(big.Int),
	})

	currentBalance, _ := cbt.getBalance(chainID, id)
	go cbt.publishChangeEvent(id, new(big.Int), currentBalance.GetBalance())
	return balance, nil
}

func (cbt *ConsumerBalanceTracker) handleRegistrationEvent(event registry.AppEventIdentityRegistration) {
	switch event.Status {
	case registry.InProgress:
		cbt.alignWithTransactor(event.ChainID, event.ID)
	case registry.Registered:
		cbt.removeTransactorBounty(event.ChainID, event.ID)
		cbt.ForceBalanceUpdate(event.ChainID, event.ID)
	}
}

func (cbt *ConsumerBalanceTracker) alignWithTransactor(chainID int64, id identity.Identity) {
	balance, ok := cbt.getBalance(chainID, id)
	if ok {
		// do not override existing values with transactor data if it is not 0
		if balance.BCBalance.Cmp(big.NewInt(0)) != 0 {
			return
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	go func() {
		select {
		case <-cbt.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	bountyAmount := cbt.getTransactorBalance(ctx, chainID, id)
	if bountyAmount == nil {
		return
	}

	c := ConsumerBalance{
		BCBalance:          bountyAmount,
		BCSettled:          new(big.Int),
		GrandTotalPromised: new(big.Int),
	}

	cbt.setBalance(chainID, id, c)
	cbt.setTransactorBounty(chainID, id, bountyAmount)
	go cbt.publishChangeEvent(id, balance.GetBalance(), c.GetBalance())
}

func (cbt *ConsumerBalanceTracker) getTransactorBalance(ctx context.Context, chainID int64, id identity.Identity) *big.Int {
	data, err := cbt.identityRegistrationStatus(ctx, id, chainID)
	if err != nil {
		log.Error().Err(fmt.Errorf("could not fetch registration status from transactor: %w", err))
		return nil
	}

	if data.Status != registry.TransactorRegistrationEntryStatusCreated &&
		data.Status != registry.TransactorRegistrationEntryStatusPriceIncreased {
		return nil
	}

	if data.BountyAmount == nil || data.BountyAmount.Cmp(big.NewInt(0)) == 0 {
		// if we've got no bounty, get myst balance from BC and use that as bounty
		b, err := cbt.getUnregisteredChannelBalance(chainID, id)
		if err != nil {
			log.Error().Err(err).Msg("could not get unregistered balance")
			return nil
		}

		data.BountyAmount = b
	}

	log.Debug().Msgf("Loaded transactor state, current balance: %v MYST", data.BountyAmount)
	return data.BountyAmount
}

// recoverGrandTotalPromised loads the grand total of the identity and keeps trying while
// Hermes is unavailable. It returns an error only if the chain is unknown or the node stops first.
func (cbt *ConsumerBalanceTracker) recoverGrandTotalPromised(chainID int64, id identity.Identity) error {
	hermes, err := cbt.addressProvider.GetActiveHermes(chainID)
	if err != nil {
		return fmt.Errorf("could not get active hermes address: %w", err)
	}

	attempt := cbt.loadGrandTotal
	if cbt.isGrandTotalKnown(chainID, id) {
		// A balance update has loaded the total before the unlock. The identity may have
		// promised more on another node since, so keep asking until Hermes confirms it.
		attempt = cbt.requestGrandTotal
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		select {
		case <-cbt.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	load := func() error {
		// Connects do not need a slot. Otherwise they would have to wait for all these loads.
		select {
		case cbt.grandTotalLoadSlots <- struct{}{}:
			defer func() { <-cbt.grandTotalLoadSlots }()
		case <-ctx.Done():
			return ctx.Err()
		}

		return attempt(ctx, chainID, id, hermes)
	}

	failures := 0
	onFailure := func(err error, next time.Duration) {
		failures++
		level := zerolog.DebugLevel
		if failures == 1 {
			level = zerolog.WarnLevel
		}
		log.WithLevel(level).Err(err).Str("identity", id.Address).Int("attempt", failures).
			Msgf("Could not load Grand Total Promised, will retry in %s", next)
	}

	err = backoff.RetryNotify(load, backoff.WithContext(cbt.newGrandTotalBackOff(), ctx), onFailure)
	if err == nil && failures > 0 {
		log.Info().Str("identity", id.Address).Msgf("Loaded Grand Total Promised after %d failed attempts", failures)
	}

	return err
}

func (cbt *ConsumerBalanceTracker) isGrandTotalKnown(chainID int64, id identity.Identity) bool {
	hermes, err := cbt.addressProvider.GetActiveHermes(chainID)
	if err != nil {
		return false
	}

	_, err = cbt.consumerGrandTotalsStorage.Get(chainID, id, hermes)
	return err == nil
}

// newGrandTotalBackOff never gives up. The pauses are randomized, so that identities which
// were unlocked together do not retry together.
func newGrandTotalBackOff() backoff.BackOff {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = 2 * time.Second
	b.Multiplier = 2
	b.MaxInterval = 2 * time.Minute
	b.MaxElapsedTime = 0

	return b
}

// EnsureGrandTotal loads the amount that the identity has already promised to the given
// Hermes, unless it is known. If it returns an error, the identity must not make payments:
// Hermes rejects promises that do not continue from the previous total.
func (cbt *ConsumerBalanceTracker) EnsureGrandTotal(chainID int64, id identity.Identity, hermesID common.Address) error {
	ctx, cancel := context.WithTimeout(context.Background(), grandTotalLoadTimeout)
	defer cancel()

	return cbt.loadGrandTotal(ctx, chainID, id, hermesID)
}

// grandTotalPromised returns the amount promised to the active Hermes and loads it first if needed.
func (cbt *ConsumerBalanceTracker) grandTotalPromised(chainID int64, id identity.Identity) (*big.Int, error) {
	hermes, err := cbt.addressProvider.GetActiveHermes(chainID)
	if err != nil {
		return nil, fmt.Errorf("could not get active hermes address: %w", err)
	}

	if err := cbt.EnsureGrandTotal(chainID, id, hermes); err != nil {
		return nil, err
	}

	return cbt.consumerGrandTotalsStorage.Get(chainID, id, hermes)
}

// loadGrandTotal makes one attempt to load the grand total, unless it is known.
func (cbt *ConsumerBalanceTracker) loadGrandTotal(ctx context.Context, chainID int64, id identity.Identity, hermesID common.Address) error {
	_, err := cbt.consumerGrandTotalsStorage.Get(chainID, id, hermesID)
	if !errors.Is(err, ErrNotFound) {
		return err
	}

	return cbt.requestGrandTotal(ctx, chainID, id, hermesID)
}

// requestGrandTotal makes one attempt to load the grand total. Callers that ask for the same
// identity at the same time share the attempt. It goes on if ctx ends first.
func (cbt *ConsumerBalanceTracker) requestGrandTotal(ctx context.Context, chainID int64, id identity.Identity, hermesID common.Address) error {
	key := fmt.Sprintf("%v_%v", newBalanceKey(chainID, id), hermesID.Hex())
	attempt := cbt.grandTotalLoads.DoChan(key, func() (interface{}, error) {
		return nil, cbt.fetchGrandTotal(chainID, id, hermesID)
	})

	select {
	case result := <-attempt:
		return result.Err
	case <-ctx.Done():
		return fmt.Errorf("stopped waiting for hermes: %w", ctx.Err())
	}
}

func (cbt *ConsumerBalanceTracker) fetchGrandTotal(chainID int64, id identity.Identity, hermesID common.Address) error {
	if cbt.isStopped() {
		return errTrackerStopped
	}

	activeHermes, err := cbt.addressProvider.GetActiveHermes(chainID)
	if err != nil {
		return fmt.Errorf("could not get active hermes address: %w", err)
	}
	if hermesID != activeHermes {
		return fmt.Errorf("hermes %s is not the active one (%s)", hermesID.Hex(), activeHermes.Hex())
	}

	// The identity may have promised more on another node since the last answer was cached.
	data, err := cbt.getConsumerInfo(chainID, id, 0)
	if err != nil {
		return err
	}

	promised, _, err := cbt.raiseGrandTotal(data, chainID, id)
	if err != nil {
		return err
	}

	log.Debug().Msgf("Loaded hermes state: already promised: %v", promised)
	return nil
}

// getConsumerInfo asks Hermes about the identity. The result is empty if Hermes has no record of it.
func (cbt *ConsumerBalanceTracker) getConsumerInfo(chainID int64, id identity.Identity, cacheTime time.Duration) (HermesUserInfo, error) {
	data, err := cbt.consumerInfoGetter.GetConsumerData(chainID, id.Address, cacheTime)
	if isUnknownToHermes(err) {
		return HermesUserInfo{}, nil
	}

	return data, err
}

// raiseGrandTotal raises the grand total to the amount that is promised according to Hermes and
// returns both. A higher total stays: the latest promise may still be on its way to Hermes.
func (cbt *ConsumerBalanceTracker) raiseGrandTotal(data HermesUserInfo, chainID int64, id identity.Identity) (promised, grandTotal *big.Int, err error) {
	promised, err = cbt.promisedAmount(data, chainID, id)
	if err != nil {
		return nil, nil, err
	}

	hermes, err := cbt.addressProvider.GetActiveHermes(chainID)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get active hermes address: %w", err)
	}

	// The answer may have arrived after the node has stopped.
	if cbt.isStopped() {
		return nil, nil, errTrackerStopped
	}

	grandTotal, err = cbt.consumerGrandTotalsStorage.Get(chainID, id, hermes)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, nil, err
	}
	if err == nil && grandTotal.Cmp(promised) >= 0 {
		return promised, grandTotal, nil
	}

	if err := cbt.consumerGrandTotalsStorage.Store(chainID, id, hermes, promised); err != nil {
		return nil, nil, err
	}

	grandTotal, err = cbt.consumerGrandTotalsStorage.Get(chainID, id, hermes)
	return promised, grandTotal, err
}

// promisedAmount returns the amount that the identity has promised according to Hermes.
func (cbt *ConsumerBalanceTracker) promisedAmount(data HermesUserInfo, chainID int64, id identity.Identity) (*big.Int, error) {
	promised := new(big.Int)
	if data.LatestPromise.Amount != nil {
		promised = data.LatestPromise.Amount
	}

	if isSettledBiggerThanPromised(data.Settled, promised) {
		return cbt.getPromisedWhenSettledIsBigger(data, chainID, id.ToCommonAddress())
	}

	return promised, nil
}

// Stop ends all background work of the tracker. Balances do not change after it has returned.
func (cbt *ConsumerBalanceTracker) Stop() {
	cbt.once.Do(func() {
		cbt.balances.Lock()
		defer cbt.balances.Unlock()

		close(cbt.stop)
	})
}

func (cbt *ConsumerBalanceTracker) isStopped() bool {
	select {
	case <-cbt.stop:
		return true
	default:
		return false
	}
}

func (cbt *ConsumerBalanceTracker) getBalance(chainID int64, id identity.Identity) (ConsumerBalance, bool) {
	cbt.balances.Lock()
	defer cbt.balances.Unlock()

	if v, ok := cbt.balances.valuesMap[newBalanceKey(chainID, id)]; ok {
		return v, true
	}

	return ConsumerBalance{
		BCBalance:          new(big.Int),
		BCSettled:          new(big.Int),
		GrandTotalPromised: new(big.Int),
	}, false
}

func (cbt *ConsumerBalanceTracker) setBalance(chainID int64, id identity.Identity, balance ConsumerBalance) {
	cbt.balances.Lock()
	defer cbt.balances.Unlock()

	if cbt.isStopped() {
		return
	}

	cbt.balances.valuesMap[newBalanceKey(chainID, id)] = balance
}

// setChannelBalance is setBalance for an identity that has a channel. The grand total may have
// been raised after it was read for this balance, so it never replaces a higher one.
func (cbt *ConsumerBalanceTracker) setChannelBalance(chainID int64, id identity.Identity, balance ConsumerBalance) {
	cbt.balances.Lock()
	defer cbt.balances.Unlock()

	if cbt.isStopped() {
		return
	}

	key := newBalanceKey(chainID, id)
	if known, ok := cbt.balances.valuesMap[key]; ok && known.GrandTotalPromised.Cmp(balance.GrandTotalPromised) > 0 {
		balance.GrandTotalPromised = known.GrandTotalPromised
	}
	cbt.balances.valuesMap[key] = balance
}

// raiseBalanceGrandTotal changes only the grand total of a known balance, and only to a higher one.
func (cbt *ConsumerBalanceTracker) raiseBalanceGrandTotal(chainID int64, id identity.Identity, grandTotal *big.Int) (before, after *big.Int) {
	cbt.balances.Lock()
	defer cbt.balances.Unlock()

	key := newBalanceKey(chainID, id)
	balance, ok := cbt.balances.valuesMap[key]
	if !ok || cbt.isStopped() || balance.GrandTotalPromised.Cmp(grandTotal) >= 0 {
		return nil, nil
	}

	before = balance.GetBalance()
	balance.GrandTotalPromised = grandTotal
	cbt.balances.valuesMap[key] = balance

	return before, balance.GetBalance()
}

func (cbt *ConsumerBalanceTracker) getTransactorBounty(chainID int64, id identity.Identity) (*big.Int, bool) {
	cbt.transactorBounties.Lock()
	defer cbt.transactorBounties.Unlock()

	if v, ok := cbt.transactorBounties.valuesMap[newBalanceKey(chainID, id)]; ok {
		return v, true
	}

	return nil, false
}

func (cbt *ConsumerBalanceTracker) setTransactorBounty(chainID int64, id identity.Identity, bountyAmount *big.Int) {
	cbt.transactorBounties.Lock()
	defer cbt.transactorBounties.Unlock()

	cbt.transactorBounties.valuesMap[newBalanceKey(chainID, id)] = bountyAmount
}

func (cbt *ConsumerBalanceTracker) removeTransactorBounty(chainID int64, id identity.Identity) {
	cbt.transactorBounties.Lock()
	defer cbt.transactorBounties.Unlock()

	delete(cbt.transactorBounties.valuesMap, newBalanceKey(chainID, id))
}

func (cbt *ConsumerBalanceTracker) updateGrandTotal(chainID int64, id identity.Identity, current *big.Int) {
	b, ok := cbt.getBalance(chainID, id)
	if !ok || b.OffchainNeedsSync() {
		cbt.ForceBalanceUpdate(chainID, id)
		return
	}

	// The events are published in the background, so an older one can arrive last.
	before, after := cbt.raiseBalanceGrandTotal(chainID, id, current)
	go cbt.publishChangeEvent(id, before, after)
}

// identityRegistrationStatus returns the registration status of a given identity.
func (cbt *ConsumerBalanceTracker) identityRegistrationStatus(ctx context.Context, id identity.Identity, chainID int64) (registry.TransactorStatusResponse, error) {
	var data registry.TransactorStatusResponse
	boff := backoff.WithContext(backoff.NewConstantBackOff(time.Millisecond*500), ctx)
	toRetry := func() error {
		resp, err := cbt.transactorRegistrationStatusProvider.FetchRegistrationStatus(id.Address)
		if err != nil {
			return err
		}

		var status *registry.TransactorStatusResponse
		for _, v := range resp {
			if v.ChainID == chainID {
				status = &v
				break
			}
		}

		if status == nil {
			err := fmt.Errorf("got response but failed to find status for id '%s' on chain '%d'", id.Address, chainID)
			return backoff.Permanent(err)
		}

		data = *status
		return nil
	}

	return data, backoff.Retry(toRetry, boff)
}

func (cbt *ConsumerBalanceTracker) getPromisedWhenSettledIsBigger(data HermesUserInfo, chainID int64, identityAddress common.Address) (*big.Int, error) {
	if data.IsOffchain {
		return data.Settled, nil
	}

	activeChannelAddress, err := cbt.addressProvider.GetActiveChannelAddress(chainID, identityAddress)
	if err != nil {
		return nil, fmt.Errorf("error getting active channel address: %w", err)
	}

	consumerHermes, err := cbt.blockchainInfoProvider.GetConsumerChannelsHermes(chainID, activeChannelAddress)
	if err != nil {
		return nil, fmt.Errorf("error getting consumer channels hermes: %w", err)
	}

	return consumerHermes.Settled, nil
}

func safeSub(a, b *big.Int) *big.Int {
	if a == nil || b == nil {
		return new(big.Int)
	}

	if a.Cmp(b) >= 0 {
		return new(big.Int).Sub(a, b)
	}
	return new(big.Int)
}

func isSettledBiggerThanPromised(settled, promised *big.Int) bool {
	return settled != nil && settled.Cmp(promised) == 1
}

// ConsumerBalance represents the consumer balance
type ConsumerBalance struct {
	BCBalance *big.Int
	// BCSettled is the part of GrandTotalPromised that BCBalance does not contain any more.
	BCSettled          *big.Int
	GrandTotalPromised *big.Int

	// IsOffchain is an optional indicator which marks an offchain balanace.
	// Offchain balances receive no updates on the blockchain and their
	// actual remaining balance should be retreived from hermes.
	IsOffchain       bool
	LastOffchainSync time.Time
}

// OffchainNeedsSync returns true if balance is offchain and should be synced.
func (cb ConsumerBalance) OffchainNeedsSync() bool {
	if !cb.IsOffchain {
		return false
	}

	if cb.LastOffchainSync.IsZero() {
		return true
	}

	expiresAfter := config.GetDuration(config.FlagOffchainBalanceExpiration)
	now := time.Now().UTC()
	return cb.LastOffchainSync.Add(expiresAfter).Before(now)
}

// GetBalance returns the current balance
func (cb ConsumerBalance) GetBalance() *big.Int {
	// Balance (to spend) = BCBalance - (GrandTotalPromised - BCSettled)
	return safeSub(cb.BCBalance, safeSub(cb.GrandTotalPromised, cb.BCSettled))
}
