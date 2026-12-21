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

package nat

import (
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/port"
)

const (
	// AppTopicNATTraversalMethod represent NAT traversal method topic.
	AppTopicNATTraversalMethod = "NAT-traversal-method"

	requiredConnCount = 2
	pingMaxPorts      = 20
)

// NATTraversalMethod represents information about NAT traversal methods results.
type NATTraversalMethod struct {
	Identity string
	Method   string
	Success  bool
}

// udpPortPool returns a pool of the UDP ports set by the udp.ports flag.
func udpPortPool() *port.Pool {
	udpPortRange, err := port.ParseRange(config.GetString(config.FlagUDPListenPorts))
	if err != nil {
		log.Warn().Err(err).Msg("Failed to parse UDP listen port range, using default value")

		udpPortRange, err = port.ParseRange("10000:60000")
		if err != nil {
			panic(err) // This must never happen.
		}
	}

	return port.NewFixedRangePool(udpPortRange)
}
