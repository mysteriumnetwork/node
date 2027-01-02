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

package connection

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mysteriumnetwork/node/tequilapi/contract"
)

func TestProposalFormatted(t *testing.T) {
	proposal := &contract.ProposalDTO{
		ProviderID: "0x1",
		Location:   contract.ServiceLocationDTO{IPType: "residential", Country: "CA"},
		Quality:    contract.Quality{Quality: 2.125},
		Price: contract.Price{
			PerHourTokens: contract.Tokens{Human: "0.001"},
			PerGiBTokens:  contract.Tokens{Human: "0.1"},
		},
	}

	assert.Equal(
		t,
		"| Identity: 0x1\t| Type: residential\t| Country: CA\t| Quality: 2.12\t| Price: 0.001/hour\t0.1/GiB\t|",
		proposalFormatted(proposal),
	)
}
