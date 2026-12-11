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
	"net"

	"github.com/rs/zerolog/log"

	node_config "github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/p2p/compat"
	"github.com/mysteriumnetwork/node/services/quic/connection/server"
	qc "github.com/mysteriumnetwork/node/services/quic/quic"
)

// quicSessionServer is the consumer end of a QUIC session. It hands over the
// connections the provider dials for the p2p channel and the service transport.
type quicSessionServer interface {
	Conns(ctx context.Context) (ServiceConn, ServiceConn, error)
	Close() error
}

// startQUICSession prepares the consumer end of a QUIC session and returns the URL the
// provider dials. Providers that support it join a port shared by all sessions with one
// connection; older providers get a port of their own and dial two connections.
func (m *dialer) startQUICSession(ctx context.Context, peerCompatibility int) (quicSessionServer, string, error) {
	domain := node_config.GetString(node_config.FlagQUICDomain)

	if compat.FeatureQUICSession(peerCompatibility) {
		listener, err := m.quicSessionListener()
		if err != nil {
			return nil, "", fmt.Errorf("could not start QUIC session listener: %w", err)
		}

		pending, err := listener.Expect()
		if err != nil {
			return nil, "", fmt.Errorf("could not register QUIC session: %w", err)
		}

		log.Info().Msgf("Consumer expecting provider on shared QUIC port %d", listener.Port())

		return sessionQUICServer{pending}, qc.SessionURL(domain, listener.Port(), pending.Token()), nil
	}

	// Take the listener port from the UDP port pool (--udp.ports), the range opened
	// for p2p traffic, instead of the kernel ephemeral range.
	quicServer, err := server.NewQuicServer(m.portPool)
	if err != nil {
		return nil, "", fmt.Errorf("could not create QUIC server: %w", err)
	}

	go func() {
		if err := quicServer.Start(ctx); err != nil && ctx.Err() == nil {
			log.Error().Err(err).Msg("QUIC server failed")
		}
	}()

	port, err := quicServer.WaitForListenPort(ctx)
	if err != nil {
		quicServer.Close()
		return nil, "", fmt.Errorf("could not wait for listen addr: %w", err)
	}

	peerURL := net.JoinHostPort(domain, port)
	log.Info().Msgf("Consumer expecting provider at %s", peerURL)

	return legacyQUICServer{quicServer}, peerURL, nil
}

// quicSessionListener returns the listener shared by all QUIC sessions, starting it on
// first use. It takes one port from the UDP port pool for the life of the node.
func (m *dialer) quicSessionListener() (*server.SessionListener, error) {
	m.quicSessionsMu.Lock()
	defer m.quicSessionsMu.Unlock()

	if m.quicSessions != nil {
		return m.quicSessions, nil
	}

	tlsc, err := server.SessionTLSConfig()
	if err != nil {
		return nil, err
	}

	listener, err := server.NewSessionListener(m.portPool, tlsc)
	if err != nil {
		return nil, err
	}

	m.quicSessions = listener

	return listener, nil
}

type sessionQUICServer struct {
	*server.PendingSession
}

func (s sessionQUICServer) Conns(ctx context.Context) (ServiceConn, ServiceConn, error) {
	conn1, conn2, err := s.PendingSession.Conns(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get QUIC session connection: %w", err)
	}

	return conn1, conn2, nil
}

type legacyQUICServer struct {
	*server.QuicServer
}

func (s legacyQUICServer) Conns(ctx context.Context) (ServiceConn, ServiceConn, error) {
	conn1, err := s.CommunicationConn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get QUIC communication connection: %w", err)
	}
	conn2, err := s.TransportConn(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get QUIC transport connection: %w", err)
	}

	return conn1, conn2, nil
}
