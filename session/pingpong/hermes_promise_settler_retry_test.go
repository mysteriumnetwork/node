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
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/identity/registry"
	"github.com/mysteriumnetwork/node/session/pingpong/event"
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
