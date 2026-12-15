/*
 * Copyright (C) 2023 The "MysteriumNetwork/node" Authors.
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

package beneficiary

import (
	"strings"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/eventbus"
)

const (
	bucket = "beneficiary-address"
)

// ErrInvalidAddress represents invalid address error
var (
	ErrInvalidAddress = errors.New("invalid address")
	ErrNotFound       = errors.New("beneficiary not found")
)

type localStorage interface {
	Store(bucket string, data interface{}) error
	GetOneByField(bucket string, fieldName string, key interface{}, to interface{}) error
}

// BeneficiaryStorage handles storing of beneficiary address
type BeneficiaryStorage interface {
	Address(identity string) (string, error)
	Save(identity, address string) error
}

type chainBeneficiaryProvider interface {
	GetBeneficiary(identity common.Address) (common.Address, error)
}

// AddressStorage handles storing of beneficiary address
type AddressStorage struct {
	storage   localStorage
	chain     chainBeneficiaryProvider
	publisher eventbus.Publisher
}

// NewAddressStorage constructor
func NewAddressStorage(storage localStorage, chain chainBeneficiaryProvider, publisher eventbus.Publisher) *AddressStorage {
	return &AddressStorage{
		storage:   storage,
		chain:     chain,
		publisher: publisher,
	}
}

// Save beneficiary address for identity. If it differs from the beneficiary
// earnings were settled to so far, AppTopicBeneficiaryChanged is published.
func (as *AddressStorage) Save(identity, address string) error {
	if !common.IsHexAddress(address) {
		return ErrInvalidAddress
	}

	previous := as.currentBeneficiary(identity)

	store := &storedBeneficiary{
		ID:          strings.ToLower(identity),
		Beneficiary: address,
		LastUpdated: time.Now().UTC(),
	}
	if err := as.storage.Store(bucket, store); err != nil {
		return err
	}

	previous, address = normalizeAddress(previous), normalizeAddress(address)
	if previous != address {
		as.publisher.Publish(AppTopicBeneficiaryChanged, AppEventBeneficiaryChanged{
			Identity:    strings.ToLower(identity),
			Stage:       ChangeStageSaved,
			Previous:    previous,
			Beneficiary: address,
		})
	}

	return nil
}

// currentBeneficiary returns the beneficiary earnings are settled to: the one stored
// on the node if there is one, else the one on-chain. Empty if it can't be determined.
func (as *AddressStorage) currentBeneficiary(identity string) string {
	stored, err := as.Address(identity)
	if err == nil {
		return stored
	}
	if !errors.Is(err, ErrNotFound) {
		log.Warn().Err(err).Str("identity", identity).Msg("Failed to read stored beneficiary, reporting the change without it")
		return ""
	}

	onChain, err := as.chain.GetBeneficiary(common.HexToAddress(identity))
	if err != nil {
		log.Warn().Err(err).Str("identity", identity).Msg("Failed to get beneficiary on-chain, reporting the change without it")
		return ""
	}
	return onChain.Hex()
}

// normalizeAddress returns the address as 0x-prefixed lowercase hex, so the
// same address compares and reports equally whatever its case or prefix.
func normalizeAddress(address string) string {
	if !common.IsHexAddress(address) {
		return strings.ToLower(address)
	}
	return strings.ToLower(common.HexToAddress(address).Hex())
}

// Address retrieve beneficiary address for identity
func (as *AddressStorage) Address(identity string) (string, error) {
	result := &storedBeneficiary{}
	err := as.storage.GetOneByField(bucket, "ID", strings.ToLower(identity), result)
	if err != nil {
		if errors.Is(err, storm.ErrNotFound) {
			return "", ErrNotFound
		}
		return "", err
	}

	return result.Beneficiary, nil
}

type storedBeneficiary struct {
	ID          string `storm:"id"`
	Beneficiary string
	LastUpdated time.Time
}
