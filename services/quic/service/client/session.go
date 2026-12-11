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

package client

import (
	"context"
	"crypto/tls"
	"fmt"

	"github.com/quic-go/quic-go"

	"github.com/mysteriumnetwork/node/services/quic/mux"
	qc "github.com/mysteriumnetwork/node/services/quic/quic"
	"github.com/mysteriumnetwork/node/services/quic/streams"
)

// DialSession joins a session on the consumer's shared QUIC port with one connection
// that carries both the p2p channel and the service transport. The token from the
// session URL names the session; it is sent inside the encrypted connection. A nil
// tlsc verifies the consumer against the system roots.
//
// Unlike DialCommunication and DialTransport it does not redial: a lost connection
// ends the session, and the consumer starts a new one.
func DialSession(ctx context.Context, addr, token string, tlsc *tls.Config) (*streams.QuicConnection, *streams.QuicConnection, error) {
	if tlsc == nil {
		tlsc = &tls.Config{}
	} else {
		tlsc = tlsc.Clone()
	}
	tlsc.NextProtos = []string{qc.ProtocolSession}

	conf := quicConfig
	conn, err := quic.DialAddr(ctx, addr, tlsc, &conf)
	if err != nil {
		return nil, nil, fmt.Errorf("dial failed: %w", err)
	}

	if err := sendToken(conn, token); err != nil {
		_ = conn.CloseWithError(300, "session token not sent")
		return nil, nil, err
	}

	session := mux.New(conn)

	return &streams.QuicConnection{Connection: session.Conn(mux.KindChannel)},
		&streams.QuicConnection{Connection: session.Conn(mux.KindTransport)},
		nil
}

func sendToken(conn *quic.Conn, token string) error {
	stream, err := conn.OpenUniStream()
	if err != nil {
		return fmt.Errorf("failed to open token stream: %w", err)
	}

	if _, err := stream.Write([]byte(token)); err != nil {
		stream.CancelWrite(0)
		return fmt.Errorf("failed to send session token: %w", err)
	}

	if err := stream.Close(); err != nil {
		return fmt.Errorf("failed to close token stream: %w", err)
	}

	return nil
}
