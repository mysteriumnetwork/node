/*
 * Copyright (C) 2025 The "MysteriumNetwork/node" Authors.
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

package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/port"
	qc "github.com/mysteriumnetwork/node/services/quic/quic"
	"github.com/mysteriumnetwork/node/services/quic/streams"
)

// listenAttempts limits retries when a port from the pool gets taken
// between the availability check and the listen call.
const listenAttempts = 5

// QuicServer represents QUIC server.
type QuicServer struct {
	tlsc     *tls.Config
	portPool port.ServicePortSupplier

	listener *quic.Listener

	mu                sync.RWMutex
	communicationConn qc.Connection
	transportConn     qc.Connection
}

// NewQuicServer creates new QUIC server. The listener takes its port from portPool,
// which is the node UDP port range (--udp.ports), so it is covered by the same firewall
// rules as other p2p connections. With a nil portPool the OS picks a random port.
func NewQuicServer(portPool port.ServicePortSupplier) (*QuicServer, error) {
	key := config.GetString(config.FlagQUICKey)
	cert := config.GetString(config.FlagQUICCert)

	tlsCert, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, fmt.Errorf("failed to load certificates: %w", err)
	}

	tlsc := &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		NextProtos:   []string{qc.ProtocolCommunication, qc.ProtocolTransport},
		MinVersion:   tls.VersionTLS13,
	}

	return &QuicServer{
		tlsc:     tlsc,
		portPool: portPool,
	}, nil
}

// Start starts QUIC server.
func (s *QuicServer) Start(ctx context.Context) error {
	err := s.listenAndServeQUIC(ctx, s.tlsc)
	if err != nil {
		return fmt.Errorf("failed to listen and serve QUIC: %w", err)
	}

	return nil
}

// Close closes QUIC server.
func (s *QuicServer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []error

	if s.listener != nil {
		if err := s.listener.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close listener: %w", err))
		}
		s.listener = nil
	}

	if s.communicationConn != nil {
		if err := s.communicationConn.CloseWithError(0, "server closed"); err != nil {
			errs = append(errs, fmt.Errorf("failed to close communication connection: %w", err))
		}
		s.communicationConn = nil
	}

	if s.transportConn != nil {
		if err := s.transportConn.CloseWithError(0, "server closed"); err != nil {
			errs = append(errs, fmt.Errorf("failed to close transport connection: %w", err))
		}
		s.transportConn = nil
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors during QUIC server close: %v", errs)
	}

	return nil
}

// CommunicationConn returns communication connection.
func (s *QuicServer) CommunicationConn(ctx context.Context) (*streams.QuicConnection, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("context done: %w", ctx.Err())
		default:
			if s.communicationConn != nil {
				return &streams.QuicConnection{
					Connection: s.communicationConn,
				}, nil
			}

			log.Debug().Msg("Waiting for communication connection")
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// TransportConn returns transport connection.
func (s *QuicServer) TransportConn(ctx context.Context) (*streams.QuicConnection, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("context done: %w", ctx.Err())
		default:
			if s.transportConn != nil {
				return &streams.QuicConnection{
					Connection: s.transportConn,
				}, nil
			}

			log.Debug().Msg("Waiting for transport connection")
			time.Sleep(200 * time.Millisecond)
		}
	}
}

func (s *QuicServer) listenAndServeQUIC(ctx context.Context, tlsc *tls.Config) error {
	listener, err := s.listen(tlsc, &quic.Config{
		KeepAlivePeriod:       qc.KeepAlivePeriod,
		MaxIdleTimeout:        qc.MaxIdleTimeout,
		MaxIncomingStreams:    10000,
		MaxIncomingUniStreams: 10000,
	})
	if err != nil {
		return fmt.Errorf("failed to listen for quic connection %w", err)
	}

	s.mu.Lock()
	s.listener = listener
	s.mu.Unlock()

	// Ensure listener is closed when context is cancelled
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.listener != nil {
			s.listener.Close()
			s.listener = nil
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			// Use the local reference: Close() may reset s.listener concurrently.
			c, err := listener.Accept(ctx)
			if err != nil {
				s.mu.RLock()
				listenerClosed := s.listener == nil
				s.mu.RUnlock()
				if listenerClosed {
					log.Debug().Msg("QUIC listener closed, exiting accept loop")
					return nil
				}
				log.Error().Err(err).Msg("failed to accept QUIC connection")
				continue
			}

			s.mu.Lock()
			switch c.ConnectionState().TLS.NegotiatedProtocol {
			case qc.ProtocolCommunication:
				log.Info().Msg("Setting communication connection")
				if s.communicationConn != nil {
					log.Warn().Msg("Closing old communication connection before replacing")
					s.communicationConn.CloseWithError(0, "replaced by new connection")
				}
				s.communicationConn = c
			case qc.ProtocolTransport:
				log.Info().Msg("Setting transport connection")
				if s.transportConn != nil {
					log.Warn().Msg("Closing old transport connection before replacing")
					s.transportConn.CloseWithError(0, "replaced by new connection")
				}
				s.transportConn = c
			}
			s.mu.Unlock()
		}
	}
}

func (s *QuicServer) listen(tlsc *tls.Config, conf *quic.Config) (*quic.Listener, error) {
	return listenOnPool(s.portPool, tlsc, conf)
}

// listenOnPool creates a QUIC listener on a port from the port pool. The pool only checks
// that a port is free, so another socket may take it before the listen call; such
// ports are skipped. Without a port pool the OS picks a random port.
func listenOnPool(portPool port.ServicePortSupplier, tlsc *tls.Config, conf *quic.Config) (*quic.Listener, error) {
	if portPool == nil {
		return quic.ListenAddr("", tlsc, conf)
	}

	var lastErr error
	for i := 0; i < listenAttempts; i++ {
		p, err := portPool.Acquire()
		if err != nil {
			return nil, fmt.Errorf("could not acquire port for QUIC listener: %w", err)
		}

		listener, err := quic.ListenAddr(fmt.Sprintf(":%d", p.Num()), tlsc, conf)
		if err == nil {
			return listener, nil
		}

		log.Debug().Err(err).Msgf("Could not listen for QUIC on port %d, trying another one", p.Num())
		lastErr = err
	}

	return nil, fmt.Errorf("no free port for QUIC listener after %d attempts: %w", listenAttempts, lastErr)
}

// WaitForListenPort waits for listen port.
func (s *QuicServer) WaitForListenPort(ctx context.Context) (string, error) {
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
			s.mu.RLock()
			listener := s.listener
			s.mu.RUnlock()

			if listener != nil {
				_, port, err := net.SplitHostPort(listener.Addr().String())
				if err != nil {
					return "", fmt.Errorf("failed to split host port: %w", err)
				}

				return port, nil
			}

			log.Info().Msg("Waiting for listen address")
			time.Sleep(200 * time.Millisecond)
		}
	}
}
