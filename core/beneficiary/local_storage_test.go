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
	"errors"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/mysteriumnetwork/node/core/storage/boltdb"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLocalBeneficiaryStorage(t *testing.T) {
	// given:
	dir, err := os.MkdirTemp("/tmp", "mysttest")
	assert.NoError(t, err)

	defer os.RemoveAll(dir)
	db, err := boltdb.NewStorage(dir)
	assert.NoError(t, err)
	localBeneficiaryStorage := NewAddressStorage(db, &fakeChainBeneficiary{}, mocks.NewEventBus())

	// when
	_, err = localBeneficiaryStorage.Address("random")
	assert.Error(t, err)

	// when
	assert.NoError(t, localBeneficiaryStorage.Save("0xaA11111111111111111111111111111111111111", "0xaaa3333333333333333333333333333333333333"))
	assert.NoError(t, localBeneficiaryStorage.Save("0x2222222222222222222222222222222222222222", "0x6666666666666666666666666666666666666666"))

	addr, err := localBeneficiaryStorage.Address("0xaa11111111111111111111111111111111111111")
	assert.NoError(t, err)
	assert.Equal(t, "0xaaa3333333333333333333333333333333333333", addr)

	addr, err = localBeneficiaryStorage.Address("0x2222222222222222222222222222222222222222")
	assert.NoError(t, err)
	assert.Equal(t, "0x6666666666666666666666666666666666666666", addr)
}

func TestLocalBeneficiaryStorage_PublishesChanges(t *testing.T) {
	// given:
	db, err := boltdb.NewStorage(t.TempDir())
	require.NoError(t, err)
	defer db.Close()

	bus := mocks.NewEventBus()
	chain := &fakeChainBeneficiary{address: common.HexToAddress("0x1111111111111111111111111111111111111111")}
	localBeneficiaryStorage := NewAddressStorage(db, chain, bus)
	id := "0xAA11111111111111111111111111111111111111"

	// when: the beneficiary already set on-chain is saved
	require.NoError(t, localBeneficiaryStorage.Save(id, "0x1111111111111111111111111111111111111111"))

	// then: nothing is reported
	assert.Empty(t, bus.GetEventHistory())

	// when: another beneficiary is saved
	require.NoError(t, localBeneficiaryStorage.Save(id, "0xAAA3333333333333333333333333333333333333"))

	// then: the change is reported
	assert.Equal(t, []mocks.EventBusEntry{{
		Topic: AppTopicBeneficiaryChanged,
		Event: AppEventBeneficiaryChanged{
			Identity:    "0xaa11111111111111111111111111111111111111",
			Stage:       ChangeStageSaved,
			Previous:    "0x1111111111111111111111111111111111111111",
			Beneficiary: "0xaaa3333333333333333333333333333333333333",
		},
	}}, bus.GetEventHistory())

	// when: the same beneficiary is saved again, in other case and without the prefix
	bus.Clear()
	require.NoError(t, localBeneficiaryStorage.Save(id, "aaa3333333333333333333333333333333333333"))

	// then: nothing is reported
	assert.Empty(t, bus.GetEventHistory())

	// when: another beneficiary is saved
	require.NoError(t, localBeneficiaryStorage.Save(id, "0x6666666666666666666666666666666666666666"))

	// then: the change is reported from the stored one, not the one on-chain
	assert.Equal(t, []mocks.EventBusEntry{{
		Topic: AppTopicBeneficiaryChanged,
		Event: AppEventBeneficiaryChanged{
			Identity:    "0xaa11111111111111111111111111111111111111",
			Stage:       ChangeStageSaved,
			Previous:    "0xaaa3333333333333333333333333333333333333",
			Beneficiary: "0x6666666666666666666666666666666666666666",
		},
	}}, bus.GetEventHistory())

	// when: an invalid beneficiary is saved
	bus.Clear()
	assert.ErrorIs(t, localBeneficiaryStorage.Save(id, "not an address"), ErrInvalidAddress)

	// then: nothing is reported
	assert.Empty(t, bus.GetEventHistory())
}

func TestLocalBeneficiaryStorage_ReportsChangeWhenChainLookupFails(t *testing.T) {
	// given:
	db, err := boltdb.NewStorage(t.TempDir())
	require.NoError(t, err)
	defer db.Close()

	bus := mocks.NewEventBus()
	localBeneficiaryStorage := NewAddressStorage(db, &fakeChainBeneficiary{err: errors.New("rpc down")}, bus)

	// when
	require.NoError(t, localBeneficiaryStorage.Save("0xaa11111111111111111111111111111111111111", "0x6666666666666666666666666666666666666666"))

	// then: the change is reported without the previous beneficiary
	assert.Equal(t, []mocks.EventBusEntry{{
		Topic: AppTopicBeneficiaryChanged,
		Event: AppEventBeneficiaryChanged{
			Identity:    "0xaa11111111111111111111111111111111111111",
			Stage:       ChangeStageSaved,
			Previous:    "",
			Beneficiary: "0x6666666666666666666666666666666666666666",
		},
	}}, bus.GetEventHistory())
}

type fakeChainBeneficiary struct {
	address common.Address
	err     error
}

func (f *fakeChainBeneficiary) GetBeneficiary(common.Address) (common.Address, error) {
	return f.address, f.err
}
