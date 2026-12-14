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

package p2p

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"

	qc "github.com/mysteriumnetwork/node/services/quic/quic"
	"github.com/mysteriumnetwork/node/services/quic/service/client"
)

// dialQUICConsumer connects the provider to the consumer's end of a QUIC session. A
// session URL joins the consumer's shared port with one connection; a plain address is
// a port of this session alone, dialed once for the p2p channel and once for transport.
func dialQUICConsumer(ctx context.Context, peerURL string) (ServiceConn, ServiceConn, error) {
	if addr, token, ok := qc.ParseSessionURL(peerURL); ok {
		log.Info().Str("addr", addr).Msg("Joining QUIC session on consumer's shared port")

		conn1, conn2, err := client.DialSession(ctx, addr, token, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("could not join QUIC session: %w", err)
		}

		return conn1, conn2, nil
	}

	log.Info().Str("addr", peerURL).Msg("Dialing consumer's QUIC port")

	c := client.NewClient(peerURL)
	conn1, err := c.DialCommunication(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not dial %s: %w", qc.ProtocolCommunication, err)
	}

	conn2, err := c.DialTransport(ctx)
	if err != nil {
		conn1.Close()
		return nil, nil, fmt.Errorf("could not dial %s: %w", qc.ProtocolTransport, err)
	}

	return conn1, conn2, nil
}
