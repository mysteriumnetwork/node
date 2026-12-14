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

package pingpong

import (
	"encoding/hex"
	"encoding/json"
	stdErr "errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/node/event"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/identity/registry"
	sessionEvent "github.com/mysteriumnetwork/node/session/event"
	pinge "github.com/mysteriumnetwork/node/session/pingpong/event"
	"github.com/mysteriumnetwork/payments/crypto"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

type hermesPromiseStorage interface {
	Store(promise HermesPromise) error
	Get(chainID int64, channelID string) (HermesPromise, error)
}

type feeProvider interface {
	FetchSettleFees(chainID int64) (registry.FeesResponse, error)
}

// HermesHTTPRequester represents HTTP requests to Hermes.
type HermesHTTPRequester interface {
	PayAndSettle(rp RequestPromise) (crypto.Promise, error)
	RequestPromise(rp RequestPromise) (crypto.Promise, error)
	RevealR(r string, provider string, agreementID *big.Int) error
	UpdatePromiseFee(promise crypto.Promise, newFee *big.Int) (crypto.Promise, error)
	GetConsumerData(chainID int64, id string, cacheTime time.Duration) (HermesUserInfo, error)
	GetProviderData(chainID int64, id string) (HermesUserInfo, error)
	SyncProviderPromise(promise crypto.Promise, signer identity.Signer) error
	RefreshLatestProviderPromise(chainID int64, id string, hashlock, recoveryData []byte, signer identity.Signer) (crypto.Promise, error)
}

type encryption interface {
	Decrypt(addr common.Address, encrypted []byte) ([]byte, error)
	Encrypt(addr common.Address, plaintext []byte) ([]byte, error)
}

// HermesCallerFactory represents Hermes caller factory.
type HermesCallerFactory func(url string) HermesHTTPRequester

// HermesPromiseHandlerDeps represents the HermesPromiseHandler dependencies.
type HermesPromiseHandlerDeps struct {
	HermesPromiseStorage hermesPromiseStorage
	FeeProvider          feeProvider
	Encryption           encryption
	EventBus             eventbus.Publisher
	HermesURLGetter      hermesURLGetter
	HermesCallerFactory  HermesCallerFactory
	Signer               identity.SignerFactory
	Chains               []int64
}

// HermesPromiseHandler handles the hermes promises for ongoing sessions.
type HermesPromiseHandler struct {
	deps           HermesPromiseHandlerDeps
	queue          chan enqueuedRequest
	stop           chan struct{}
	stopOnce       sync.Once
	startOnce      sync.Once
	transactorFees map[int64]registry.FeesResponse

	refreshLock sync.Mutex
	lastRefresh map[string]time.Time // last promise refresh after a failed R recovery, by provider and hermes
}

// NewHermesPromiseHandler returns a new instance of hermes promise handler.
func NewHermesPromiseHandler(deps HermesPromiseHandlerDeps) *HermesPromiseHandler {
	if len(deps.Chains) == 0 {
		deps.Chains = []int64{config.GetInt64(config.FlagChain1ChainID), config.GetInt64(config.FlagChain2ChainID)}
	}

	return &HermesPromiseHandler{
		deps:           deps,
		queue:          make(chan enqueuedRequest, 100),
		stop:           make(chan struct{}),
		transactorFees: make(map[int64]registry.FeesResponse),
	}
}

type enqueuedRequest struct {
	errChan     chan error
	r           []byte
	em          crypto.ExchangeMessage
	providerID  identity.Identity
	requestFunc func(rp RequestPromise) (crypto.Promise, error)
	sessionID   string
}

type hermesURLGetter interface {
	GetHermesURL(chainID int64, address common.Address) (string, error)
}

// RequestPromise adds the request to the queue.
func (aph *HermesPromiseHandler) RequestPromise(r []byte, em crypto.ExchangeMessage, providerID identity.Identity, sessionID string) <-chan error {
	er := enqueuedRequest{
		r:          r,
		em:         em,
		providerID: providerID,
		errChan:    make(chan error),
		sessionID:  sessionID,
	}

	hermesID := common.HexToAddress(em.HermesID)
	hermesCaller, err := aph.getHermesCaller(em.ChainID, hermesID)
	if err != nil {
		go func() {
			er.errChan <- fmt.Errorf("could not get hermes caller: %w", err)
		}()
		return er.errChan
	}

	er.requestFunc = aph.makeRequestPromiseFunc(providerID, hermesCaller)

	aph.queue <- er
	return er.errChan
}

func (aph *HermesPromiseHandler) makeRequestPromiseFunc(providerID identity.Identity, caller HermesHTTPRequester) func(rp RequestPromise) (crypto.Promise, error) {
	return func(rp RequestPromise) (crypto.Promise, error) {
		p, err := caller.RequestPromise(rp)
		if err == nil {
			return p, nil
		}

		if !stdErr.Is(err, ErrInvalidPreviuosLatestPromise) {
			// We can only really handle the previuos promise is invalid error.
			return crypto.Promise{}, err
		}

		chid, err := crypto.GenerateProviderChannelID(providerID.Address, rp.ExchangeMessage.HermesID)
		if err != nil {
			return crypto.Promise{}, fmt.Errorf("failed to generate provider ID in promise sync: %w", err)
		}

		stored, err := aph.deps.HermesPromiseStorage.Get(rp.ExchangeMessage.ChainID, chid)
		if err != nil {
			return crypto.Promise{}, fmt.Errorf("failed to get last known promise from bolt: %w", err)
		}

		signer := aph.deps.Signer(providerID)
		if err := caller.SyncProviderPromise(stored.Promise, signer); err != nil {
			return crypto.Promise{}, fmt.Errorf("failed to sync to last known promise: %w", err)
		}

		if err := caller.RevealR(stored.R, providerID.Address, stored.AgreementID); err != nil {
			return crypto.Promise{}, fmt.Errorf("failed to reveal R after sync: %w", err)
		}

		return caller.RequestPromise(rp)
	}
}

// PayAndSettle adds the request to the queue.
func (aph *HermesPromiseHandler) PayAndSettle(r []byte, em crypto.ExchangeMessage, providerID identity.Identity, sessionID string) <-chan error {
	er := enqueuedRequest{
		r:          r,
		em:         em,
		providerID: providerID,
		errChan:    make(chan error),
		sessionID:  sessionID,
	}

	hermesID := common.HexToAddress(em.HermesID)
	hermesCaller, err := aph.getHermesCaller(em.ChainID, hermesID)
	if err != nil {
		go func() {
			er.errChan <- fmt.Errorf("could not get hermes caller: %w", err)
		}()
		return er.errChan
	}
	er.requestFunc = hermesCaller.PayAndSettle

	aph.queue <- er
	return er.errChan
}

func (aph *HermesPromiseHandler) getFees(chainID int64) (*big.Int, error) {
	fee, ok := aph.transactorFees[chainID]
	if ok && fee.IsValid() {
		return fee.Fee, nil
	}

	if err := aph.updateFees(chainID); err != nil {
		return nil, err
	}

	if updatedFee, ok := aph.transactorFees[chainID]; ok {
		return updatedFee.Fee, nil
	}

	return nil, errors.New("failed to fetch fees")
}

func (aph *HermesPromiseHandler) updateFees(chainID int64) error {
	fees, err := aph.deps.FeeProvider.FetchSettleFees(chainID)
	if err != nil {
		return err
	}

	aph.transactorFees[chainID] = fees
	return nil
}

func (aph *HermesPromiseHandler) handleRequests() {
	log.Debug().Msgf("hermes promise handler started")
	defer log.Debug().Msgf("hermes promise handler stopped")
	for {
		select {
		case <-aph.stop:
			return
		case entry := <-aph.queue:
			aph.requestPromise(entry)
		}
	}
}

// Subscribe subscribes HermesPromiseHandler to relevant events.
func (aph *HermesPromiseHandler) Subscribe(bus eventbus.Subscriber) error {
	err := bus.SubscribeAsync(event.AppTopicNode, aph.handleNodeEvents)
	if err != nil {
		return fmt.Errorf("could not subscribe to node events: %w", err)
	}

	return nil
}

func (aph *HermesPromiseHandler) doStop() {
	aph.stopOnce.Do(func() {
		close(aph.stop)
	})
}

func (aph *HermesPromiseHandler) handleNodeEvents(e event.Payload) {
	if e.Status == event.StatusStopped {
		aph.doStop()
		return
	}
	if e.Status == event.StatusStarted {
		aph.startOnce.Do(
			func() {
				for _, c := range aph.deps.Chains {
					if err := aph.updateFees(c); err != nil {
						log.Warn().Err(err).Msg("could not fetch fees")
					}
				}

				aph.handleRequests()
			},
		)
		return
	}
}

func (aph *HermesPromiseHandler) requestPromise(er enqueuedRequest) {
	defer close(er.errChan)

	providerID := er.providerID
	hermesID := common.HexToAddress(er.em.HermesID)
	fee, err := aph.getFees(er.em.ChainID)
	if err != nil {
		er.errChan <- fmt.Errorf("no fees for chain %v: %w", er.em.ChainID, err)
		return
	}

	details := rRecoveryDetails{
		R:           hex.EncodeToString(er.r),
		AgreementID: er.em.AgreementID,
	}

	bytes, err := json.Marshal(details)
	if err != nil {
		er.errChan <- fmt.Errorf("could not marshal R recovery details: %w", err)
		return
	}

	encrypted, err := aph.deps.Encryption.Encrypt(providerID.ToCommonAddress(), bytes)
	if err != nil {
		er.errChan <- fmt.Errorf("could not encrypt R: %w", err)
		return
	}

	request := RequestPromise{
		ExchangeMessage: er.em,
		TransactorFee:   fee,
		RRecoveryData:   hex.EncodeToString(encrypted),
	}

	promise, err := er.requestFunc(request)
	err = aph.handleHermesError(err, providerID, er.em.ChainID, hermesID)
	if err != nil {
		if !errors.Is(err, errRrecovered) {
			er.errChan <- fmt.Errorf("hermes request promise error: %w", err)
			return
		}
		log.Info().Msgf("r recovered, will request again")

		promise, err = er.requestFunc(request)
		if err != nil {
			er.errChan <- fmt.Errorf("attempted to request promise again and got an error: %w", err)
			return
		}
	}

	if promise.ChainID != request.ExchangeMessage.ChainID {
		log.Debug().Msgf("Received promise with wrong chain id from hermes. Expected %v, got %v", request.ExchangeMessage.ChainID, promise.ChainID)
	}

	ap := HermesPromise{
		ChannelID:   aph.normalizeChannelID(promise.ChannelID),
		Identity:    providerID,
		HermesID:    hermesID,
		Promise:     promise,
		R:           hex.EncodeToString(er.r),
		Revealed:    false,
		AgreementID: er.em.AgreementID,
	}

	err = aph.deps.HermesPromiseStorage.Store(ap)
	if err != nil && !stdErr.Is(err, ErrAttemptToOverwrite) {
		er.errChan <- fmt.Errorf("could not store hermes promise: %w", err)
		return
	}

	aph.deps.EventBus.Publish(pinge.AppTopicHermesPromise, pinge.AppEventHermesPromise{
		Promise:    promise,
		HermesID:   hermesID,
		ProviderID: providerID,
	})
	aph.deps.EventBus.Publish(sessionEvent.AppTopicTokensEarned, sessionEvent.AppEventTokensEarned{
		ProviderID: providerID,
		SessionID:  er.sessionID,
		Total:      er.em.AgreementTotal,
	})

	err = aph.revealR(ap)
	err = aph.handleHermesError(err, providerID, ap.Promise.ChainID, hermesID)
	if err != nil {
		if errors.Is(err, errRrecovered) {
			log.Info().Msgf("r recovered")
			return
		}
		er.errChan <- fmt.Errorf("hermes reveal r error: %w", err)
		return
	}
}

func (aph *HermesPromiseHandler) normalizeChannelID(chid []byte) string {
	hexStr := common.Bytes2Hex(chid)
	return "0x" + hexStr
}

func (aph *HermesPromiseHandler) getHermesCaller(chainID int64, hermesID common.Address) (HermesHTTPRequester, error) {
	addr, err := aph.deps.HermesURLGetter.GetHermesURL(chainID, hermesID)
	if err != nil {
		return nil, fmt.Errorf("could not get hermes URL: %w", err)
	}
	return aph.deps.HermesCallerFactory(addr), nil
}

func (aph *HermesPromiseHandler) revealR(hermesPromise HermesPromise) error {
	if hermesPromise.Revealed {
		return nil
	}

	hermesCaller, err := aph.getHermesCaller(hermesPromise.Promise.ChainID, hermesPromise.HermesID)
	if err != nil {
		return fmt.Errorf("could not get hermes caller: %w", err)
	}

	err = hermesCaller.RevealR(hermesPromise.R, hermesPromise.Identity.Address, hermesPromise.AgreementID)
	handledErr := aph.handleHermesError(err, hermesPromise.Identity, hermesPromise.Promise.ChainID, hermesPromise.HermesID)
	if handledErr != nil {
		if errors.Is(err, errRrecovered) {
			log.Info().Msgf("r recovered")
			return nil
		}
		return fmt.Errorf("could not reveal R: %w", err)
	}

	hermesPromise.Revealed = true
	err = aph.deps.HermesPromiseStorage.Store(hermesPromise)
	if err != nil && !stdErr.Is(err, ErrAttemptToOverwrite) {
		return fmt.Errorf("could not store hermes promise: %w", err)
	}

	return nil
}

var errRrecovered = errors.New("R recovered")
var errPreviuosPromise = errors.New("action cannot be performed as previuos promise is invalid")

// errRecoveryDataUnusable means hermes returned R recovery data that this node
// cannot turn back into R, for example data that was not encrypted with this
// identity's key. Retrying will never succeed.
var errRecoveryDataUnusable = stdErr.New("R recovery data is unusable")

// errPromiseRefreshTooSoon means the latest promise was already refreshed for
// this provider and hermes within promiseRefreshCooldown.
var errPromiseRefreshTooSoon = stdErr.New("latest promise was refreshed recently")

// promiseRefreshCooldown limits how often a provider refreshes its latest
// promise after failed R recoveries, so a broken state cannot flood hermes.
var promiseRefreshCooldown = 10 * time.Minute

func (aph *HermesPromiseHandler) handleHermesError(err error, providerID identity.Identity, chainID int64, hermesID common.Address) error {
	if err == nil {
		return nil
	}

	switch {
	case stdErr.Is(err, ErrNeedsRRecovery):
		var aer HermesErrorResponse
		ok := stdErr.As(err, &aer)
		if !ok {
			return errors.New("could not cast errNeedsRecovery to hermesError")
		}
		recoveryErr := aph.recoverR(aer, providerID, chainID, hermesID)
		if recoveryErr == nil {
			return errRrecovered
		}
		if !stdErr.Is(recoveryErr, errRecoveryDataUnusable) {
			return recoveryErr
		}

		// Hermes holds an unrevealed latest promise whose R this node can never
		// recover, so every promise request would fail and every paid session
		// would end. Re-issue the latest promise under a hashlock we know the R
		// for, reveal it, and let the caller retry.
		log.Warn().Err(recoveryErr).Str("provider", providerID.Address).Str("hermes", hermesID.Hex()).
			Msg("R recovery data from hermes is unusable, refreshing the latest promise with a new R")
		if refreshErr := aph.refreshUnrecoverablePromise(providerID, chainID, hermesID); refreshErr != nil {
			return fmt.Errorf("could not refresh the latest promise after a failed R recovery: %w", stdErr.Join(refreshErr, recoveryErr))
		}
		log.Info().Str("provider", providerID.Address).Str("hermes", hermesID.Hex()).
			Msg("Latest promise refreshed and revealed after a failed R recovery")
		return errRrecovered
	case stdErr.Is(err, ErrHermesNoPreviousPromise):
		log.Info().Msg("no previous promise on hermes, will mark R as revealed")
		return nil
	default:
		return err
	}
}

func (aph *HermesPromiseHandler) recoverR(aerr hermesError, providerID identity.Identity, chainID int64, hermesID common.Address) error {
	log.Info().Msg("Recovering R...")
	decoded, err := hex.DecodeString(aerr.Data())
	if err != nil {
		return fmt.Errorf("could not decode R recovery details: %w: %w", errRecoveryDataUnusable, err)
	}

	decrypted, err := aph.deps.Encryption.Decrypt(providerID.ToCommonAddress(), decoded)
	if err != nil {
		return fmt.Errorf("could not decrypt R details: %w: %w", errRecoveryDataUnusable, err)
	}

	res := rRecoveryDetails{}
	err = json.Unmarshal(decrypted, &res)
	if err != nil {
		return fmt.Errorf("could not unmarshal R details: %w: %w", errRecoveryDataUnusable, err)
	}
	if res.R == "" {
		return fmt.Errorf("R recovery details contain no R: %w", errRecoveryDataUnusable)
	}

	log.Info().Msg("R recovered, will reveal...")
	hermesCaller, err := aph.getHermesCaller(chainID, hermesID)
	if err != nil {
		return fmt.Errorf("could not get hermes caller: %w", err)
	}

	err = hermesCaller.RevealR(res.R, providerID.Address, res.AgreementID)
	if err != nil {
		return fmt.Errorf("could not reveal R: %w", err)
	}

	log.Info().Msg("R recovered successfully")
	return nil
}

// refreshUnrecoverablePromise asks hermes to re-issue the provider's latest
// promise under a new hashlock whose R this node generates and keeps, stores
// it, and reveals the R. Hermes keeps the promised amount, so no earnings are
// lost; only the R that nobody can reveal is replaced.
func (aph *HermesPromiseHandler) refreshUnrecoverablePromise(providerID identity.Identity, chainID int64, hermesID common.Address) error {
	if !aph.allowPromiseRefresh(providerID, hermesID) {
		return errPromiseRefreshTooSoon
	}

	hermesCaller, err := aph.getHermesCaller(chainID, hermesID)
	if err != nil {
		return fmt.Errorf("could not get hermes caller: %w", err)
	}

	r, err := crypto.GenerateR()
	if err != nil {
		return fmt.Errorf("could not generate R: %w", err)
	}
	details := rRecoveryDetails{
		R:           hex.EncodeToString(r),
		AgreementID: big.NewInt(0),
	}
	plain, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("could not marshal R recovery details: %w", err)
	}
	encrypted, err := aph.deps.Encryption.Encrypt(providerID.ToCommonAddress(), plain)
	if err != nil {
		return fmt.Errorf("could not encrypt R: %w", err)
	}
	if aph.deps.Signer == nil {
		return stdErr.New("no signer to refresh the latest promise")
	}

	promise, err := hermesCaller.RefreshLatestProviderPromise(chainID, providerID.Address, ethcrypto.Keccak256(r), encrypted, aph.deps.Signer(providerID))
	if err != nil {
		return fmt.Errorf("could not refresh the latest promise: %w", err)
	}

	hermesPromise := HermesPromise{
		ChannelID:   aph.normalizeChannelID(promise.ChannelID),
		Identity:    providerID,
		HermesID:    hermesID,
		Promise:     promise,
		R:           details.R,
		AgreementID: details.AgreementID,
	}
	if err := aph.storePromise(hermesPromise); err != nil {
		return err
	}
	if aph.deps.EventBus != nil {
		aph.deps.EventBus.Publish(pinge.AppTopicHermesPromise, pinge.AppEventHermesPromise{
			Promise:    promise,
			HermesID:   hermesID,
			ProviderID: providerID,
		})
	}

	if err := hermesCaller.RevealR(hermesPromise.R, providerID.Address, hermesPromise.AgreementID); err != nil {
		return fmt.Errorf("could not reveal R of the refreshed promise: %w", err)
	}
	hermesPromise.Revealed = true
	return aph.storePromise(hermesPromise)
}

func (aph *HermesPromiseHandler) storePromise(hermesPromise HermesPromise) error {
	if aph.deps.HermesPromiseStorage == nil {
		return nil
	}
	if err := aph.deps.HermesPromiseStorage.Store(hermesPromise); err != nil && !stdErr.Is(err, ErrAttemptToOverwrite) {
		return fmt.Errorf("could not store hermes promise: %w", err)
	}
	return nil
}

// allowPromiseRefresh reports whether the latest promise of the provider at
// hermes may be refreshed now, and records the attempt if so.
func (aph *HermesPromiseHandler) allowPromiseRefresh(providerID identity.Identity, hermesID common.Address) bool {
	aph.refreshLock.Lock()
	defer aph.refreshLock.Unlock()

	if aph.lastRefresh == nil {
		aph.lastRefresh = make(map[string]time.Time)
	}
	key := providerID.Address + "/" + hermesID.Hex()
	if last, ok := aph.lastRefresh[key]; ok && time.Since(last) < promiseRefreshCooldown {
		return false
	}
	aph.lastRefresh[key] = time.Now()
	return true
}
