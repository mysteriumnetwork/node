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

package beneficiary

// AppTopicBeneficiaryChanged is the topic for beneficiary change events.
const AppTopicBeneficiaryChanged = "beneficiary_changed"

// ChangeStage tells how far a beneficiary change has gone.
type ChangeStage string

const (
	// ChangeStageSaved means a new beneficiary is set on the node: earnings are
	// settled to it from the next settlement on.
	ChangeStageSaved ChangeStage = "saved"
	// ChangeStageSubmitted means the node submitted the settlement that changes
	// the beneficiary on-chain.
	ChangeStageSubmitted ChangeStage = "submitted"
)

// AppEventBeneficiaryChanged is published when the beneficiary of an identity
// changes. Addresses are 0x-prefixed lowercase hex.
type AppEventBeneficiaryChanged struct {
	Identity string
	Stage    ChangeStage
	// Previous is the address earnings were settled to before the change,
	// empty if it could not be determined.
	Previous    string
	Beneficiary string
}
