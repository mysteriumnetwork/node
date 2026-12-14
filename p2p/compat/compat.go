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

package compat

// Compatibility level of P2P protocol
const Compatibility = 3

// FeaturePBP2P reports whether peer supports new wire format
// for transportMsg envelopes
func FeaturePBP2P(peerCompatibility int) bool {
	return peerCompatibility >= 1
}

// FeatureQUICSession reports whether peer can join a QUIC session on the consumer's
// shared port with one connection for both the p2p channel and the service transport.
func FeatureQUICSession(peerCompatibility int) bool {
	return peerCompatibility >= 3
}
