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
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/payments/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingHermesCaller records promise refreshes and R reveals.
type recordingHermesCaller struct {
	mockHermesCaller

	refreshErr error
	revealErr  error

	refreshes []recordedRefresh
	revealed  []string
}

type recordedRefresh struct {
	chainID      int64
	id           string
	hashlock     []byte
	recoveryData []byte
}

func (rhc *recordingHermesCaller) RefreshLatestProviderPromise(chainID int64, id string, hashlock, recoveryData []byte, signer identity.Signer) (crypto.Promise, error) {
	rhc.refreshes = append(rhc.refreshes, recordedRefresh{chainID: chainID, id: id, hashlock: hashlock, recoveryData: recoveryData})
	if rhc.refreshErr != nil {
		return crypto.Promise{}, rhc.refreshErr
	}
	return crypto.Promise{ChannelID: []byte{0xab, 0xcd}, ChainID: chainID, Amount: big.NewInt(100), Hashlock: hashlock}, nil
}

func (rhc *recordingHermesCaller) RevealR(r string, provider string, agreementID *big.Int) error {
	rhc.revealed = append(rhc.revealed, r)
	return rhc.revealErr
}

// decryptFailingEncryptor cannot decrypt anything, as with recovery data that
// was not encrypted with this identity's key. Encrypt passes data through.
type decryptFailingEncryptor struct{}

func (decryptFailingEncryptor) Decrypt(common.Address, []byte) ([]byte, error) {
	return nil, errors.New("cipher: message authentication failed")
}

func (decryptFailingEncryptor) Encrypt(_ common.Address, plaintext []byte) ([]byte, error) {
	return plaintext, nil
}

type recordingPromiseStorage struct {
	stored []HermesPromise
}

func (rps *recordingPromiseStorage) Store(promise HermesPromise) error {
	rps.stored = append(rps.stored, promise)
	return nil
}

func (rps *recordingPromiseStorage) Get(int64, string) (HermesPromise, error) {
	return HermesPromise{}, ErrNotFound
}

func newRefreshTestHandler(caller HermesHTTPRequester, enc encryption, storage hermesPromiseStorage) *HermesPromiseHandler {
	return &HermesPromiseHandler{
		deps: HermesPromiseHandlerDeps{
			HermesCallerFactory:  func(string) HermesHTTPRequester { return caller },
			HermesURLGetter:      &mockHermesURLGetter{},
			Encryption:           enc,
			HermesPromiseStorage: storage,
			EventBus:             &mockPublisher{},
			Signer:               func(identity.Identity) identity.Signer { return &identity.SignerFake{} },
		},
	}
}

// junkRecovery is what hermes returns when the latest promise was refreshed
// by someone else with recovery data this node cannot use.
func junkRecovery() HermesErrorResponse {
	return HermesErrorResponse{
		CausedBy:  ErrNeedsRRecovery.Error(),
		c:         ErrNeedsRRecovery,
		ErrorData: "0307178e96314a98582ae65a04ba98a17efe68d9045b633effec1928960ba5c8",
	}
}

func TestHermesPromiseHandler_RefreshesPromiseWhenRecoveryDataIsUnusable(t *testing.T) {
	caller := &recordingHermesCaller{}
	storage := &recordingPromiseStorage{}
	aph := newRefreshTestHandler(caller, decryptFailingEncryptor{}, storage)
	provider := identity.FromAddress("0x070a908615c53ff0aa69c4e802142791c7d9ef09")
	hermes := common.HexToAddress("0x80ed28d84792d8b153bf2f25f0c4b7a1381de4ab")

	err := aph.handleHermesError(junkRecovery(), provider, 137, hermes)

	assert.ErrorIs(t, err, errRrecovered, "the caller should retry its request")
	require.Len(t, caller.refreshes, 1)
	refresh := caller.refreshes[0]
	assert.Equal(t, int64(137), refresh.chainID)
	assert.Equal(t, provider.Address, refresh.id)

	require.Len(t, caller.revealed, 1, "the new R must be revealed")
	r, err := hex.DecodeString(caller.revealed[0])
	require.NoError(t, err)
	assert.Equal(t, ethcrypto.Keccak256(r), refresh.hashlock, "the revealed R must match the refreshed hashlock")

	var details rRecoveryDetails
	require.NoError(t, json.Unmarshal(refresh.recoveryData, &details), "recovery data must be this node's own encrypted details")
	assert.Equal(t, caller.revealed[0], details.R)

	require.NotEmpty(t, storage.stored)
	last := storage.stored[len(storage.stored)-1]
	assert.True(t, last.Revealed)
	assert.Equal(t, caller.revealed[0], last.R)
	assert.Equal(t, "0xabcd", last.ChannelID)
	assert.Equal(t, hermes, last.HermesID)
}

func TestHermesPromiseHandler_RefreshAfterFailedRecoveryIsRateLimited(t *testing.T) {
	caller := &recordingHermesCaller{}
	aph := newRefreshTestHandler(caller, decryptFailingEncryptor{}, &recordingPromiseStorage{})
	provider := identity.FromAddress("0x070a908615c53ff0aa69c4e802142791c7d9ef09")
	hermes := common.HexToAddress("0x80ed28d84792d8b153bf2f25f0c4b7a1381de4ab")

	assert.ErrorIs(t, aph.handleHermesError(junkRecovery(), provider, 137, hermes), errRrecovered)
	err := aph.handleHermesError(junkRecovery(), provider, 137, hermes)

	assert.ErrorIs(t, err, errPromiseRefreshTooSoon)
	assert.ErrorIs(t, err, errRecoveryDataUnusable)
	assert.Len(t, caller.refreshes, 1, "hermes must not be asked again within the cooldown")

	other := identity.FromAddress("0x0000953837caf55ec0b5c5e49477a263625a2e3e")
	assert.ErrorIs(t, aph.handleHermesError(junkRecovery(), other, 137, hermes), errRrecovered, "the cooldown is per provider")
}

func TestHermesPromiseHandler_DoesNotRefreshWhenRecoveredRFailsToReveal(t *testing.T) {
	caller := &recordingHermesCaller{revealErr: errors.New("hermes unavailable")}
	aph := newRefreshTestHandler(caller, &mockEncryptor{}, &recordingPromiseStorage{})
	details, err := json.Marshal(rRecoveryDetails{R: "4fd05c11f8dd6585de9855682dbebf3d261d62d9cf95626915f1599806f3b0f1", AgreementID: big.NewInt(1)})
	require.NoError(t, err)
	recovery := HermesErrorResponse{CausedBy: ErrNeedsRRecovery.Error(), c: ErrNeedsRRecovery, ErrorData: hex.EncodeToString(details)}

	err = aph.handleHermesError(recovery, identity.FromAddress("0x070a908615c53ff0aa69c4e802142791c7d9ef09"), 137, common.Address{})

	assert.Error(t, err)
	assert.NotErrorIs(t, err, errRecoveryDataUnusable)
	assert.Empty(t, caller.refreshes, "a transient reveal error must not replace a recoverable promise")
}

func TestHermesPromiseHandler_ReportsBothErrorsWhenRefreshFails(t *testing.T) {
	refreshErr := errors.New("refresh rejected")
	caller := &recordingHermesCaller{refreshErr: refreshErr}
	aph := newRefreshTestHandler(caller, decryptFailingEncryptor{}, &recordingPromiseStorage{})

	err := aph.handleHermesError(junkRecovery(), identity.FromAddress("0x070a908615c53ff0aa69c4e802142791c7d9ef09"), 137, common.Address{})

	assert.ErrorIs(t, err, refreshErr)
	assert.ErrorIs(t, err, errRecoveryDataUnusable)
	assert.NotErrorIs(t, err, errRrecovered)
	assert.Empty(t, caller.revealed)
}

func TestHermesPromiseHandler_RecoveryDetailsWithoutRAreUnusable(t *testing.T) {
	aph := newRefreshTestHandler(&recordingHermesCaller{}, &mockEncryptor{}, &recordingPromiseStorage{})
	recovery := HermesErrorResponse{CausedBy: ErrNeedsRRecovery.Error(), c: ErrNeedsRRecovery, ErrorData: hex.EncodeToString([]byte("null"))}

	err := aph.recoverR(recovery, identity.FromAddress("0x070a908615c53ff0aa69c4e802142791c7d9ef09"), 137, common.Address{})

	assert.ErrorIs(t, err, errRecoveryDataUnusable)
}
