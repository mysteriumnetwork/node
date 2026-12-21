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

package nat

// ReversePorts acquires the local ports of the connections a provider opens itself
// to a consumer that accepts inbound UDP. They need no port mapping, reachability
// check or STUN: the provider's NAT lets the consumer's replies in, as they belong to
// connections the provider opened.
func ReversePorts() ([]int, error) {
	poolPorts, err := udpPortPool().AcquireMultiple(requiredConnCount)
	if err != nil {
		return nil, err
	}

	ports := make([]int, 0, len(poolPorts))
	for _, p := range poolPorts {
		ports = append(ports, p.Num())
	}

	return ports, nil
}
