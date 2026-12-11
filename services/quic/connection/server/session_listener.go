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

package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/port"
	"github.com/mysteriumnetwork/node/services/quic/mux"
	qc "github.com/mysteriumnetwork/node/services/quic/quic"
	"github.com/mysteriumnetwork/node/services/quic/streams"
)

const (
	// tokenTimeout bounds the wait for a new connection to name its session.
	tokenTimeout = 10 * time.Second
	// tokenBytes is the size of a session token before hex encoding.
	tokenBytes = 16
	// maxTokenLen rejects tokens longer than the ones this listener issues.
	maxTokenLen = 2 * tokenBytes

	errCodeNoSession quic.ApplicationErrorCode = 1
)

// SessionTLSConfig returns the TLS config of the shared session port. The certificate
// is read again when its file changes, because the listener lives as long as the node.
func SessionTLSConfig() (*tls.Config, error) {
	r, err := newCertReloader(config.GetString(config.FlagQUICCert), config.GetString(config.FlagQUICKey))
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		GetCertificate: r.GetCertificate,
		MinVersion:     tls.VersionTLS13,
	}, nil
}

// SessionListener accepts the QUIC connections of all sessions on one UDP port, so the
// node reads every session's packets from a single socket. A provider names its session
// with the token from its session URL, written to the first unidirectional stream it opens.
type SessionListener struct {
	listener *quic.Listener
	port     int

	mu      sync.Mutex
	pending map[string]*PendingSession
}

// NewSessionListener listens on a port from portPool, or on a random port when it is nil.
func NewSessionListener(portPool port.ServicePortSupplier, tlsc *tls.Config) (*SessionListener, error) {
	tlsc = tlsc.Clone()
	tlsc.NextProtos = []string{qc.ProtocolSession}

	listener, err := listenOnPool(portPool, tlsc, &quic.Config{
		KeepAlivePeriod:       qc.KeepAlivePeriod,
		MaxIdleTimeout:        qc.MaxIdleTimeout,
		MaxIncomingStreams:    10000,
		MaxIncomingUniStreams: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to listen for QUIC sessions: %w", err)
	}

	_, portStr, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		listener.Close()
		return nil, fmt.Errorf("failed to split host port: %w", err)
	}
	listenPort, err := strconv.Atoi(portStr)
	if err != nil {
		listener.Close()
		return nil, fmt.Errorf("failed to parse listen port: %w", err)
	}

	l := &SessionListener{
		listener: listener,
		port:     listenPort,
		pending:  make(map[string]*PendingSession),
	}
	go l.acceptLoop()

	log.Info().Msgf("Accepting QUIC sessions on port %d", listenPort)

	return l, nil
}

// Port returns the UDP port providers dial.
func (l *SessionListener) Port() int {
	return l.port
}

// Expect registers a new session. Its provider must connect with the session's token.
func (l *SessionListener) Expect() (*PendingSession, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("failed to generate session token: %w", err)
	}

	p := &PendingSession{
		listener: l,
		token:    hex.EncodeToString(b),
		ready:    make(chan struct{}),
		done:     make(chan struct{}),
	}

	l.mu.Lock()
	l.pending[p.token] = p
	l.mu.Unlock()

	return p, nil
}

// Close stops accepting connections. Established sessions keep their connections.
func (l *SessionListener) Close() error {
	return l.listener.Close()
}

func (l *SessionListener) acceptLoop() {
	for {
		conn, err := l.listener.Accept(context.Background())
		if err != nil {
			if errors.Is(err, quic.ErrServerClosed) {
				return
			}
			log.Error().Err(err).Msg("Failed to accept QUIC session connection")
			continue
		}

		go l.route(conn)
	}
}

func (l *SessionListener) route(conn *quic.Conn) {
	token, err := readToken(conn)
	if err != nil {
		log.Debug().Err(err).Msgf("QUIC connection from %s did not name a session", conn.RemoteAddr())
		_ = conn.CloseWithError(errCodeNoSession, "no session token")
		return
	}

	// A token admits one connection, so a session cannot be taken over by a second one.
	l.mu.Lock()
	p, ok := l.pending[token]
	delete(l.pending, token)
	l.mu.Unlock()

	if !ok {
		log.Debug().Msgf("QUIC connection from %s named an unknown session", conn.RemoteAddr())
		_ = conn.CloseWithError(errCodeNoSession, "unknown session")
		return
	}

	p.deliver(conn)
}

func (l *SessionListener) forget(token string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.pending, token)
}

func readToken(conn *quic.Conn) (string, error) {
	ctx, cancel := context.WithTimeout(conn.Context(), tokenTimeout)
	defer cancel()

	stream, err := conn.AcceptUniStream(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to accept token stream: %w", err)
	}

	if err := stream.SetReadDeadline(time.Now().Add(tokenTimeout)); err != nil {
		return "", err
	}

	b, err := io.ReadAll(io.LimitReader(stream, maxTokenLen+1))
	if err != nil {
		return "", fmt.Errorf("failed to read token: %w", err)
	}
	if len(b) == 0 || len(b) > maxTokenLen {
		return "", fmt.Errorf("invalid token length %d", len(b))
	}

	return string(b), nil
}

// PendingSession is a session on the shared port, from registration until its end.
type PendingSession struct {
	listener *SessionListener
	token    string

	mu     sync.Mutex
	conn   *quic.Conn
	closed bool
	ready  chan struct{}
	done   chan struct{}
}

// Token returns the token the provider names the session with.
func (p *PendingSession) Token() string {
	return p.token
}

// Conns waits for the provider and returns the session's p2p channel and service
// transport connections, both carried by the provider's single QUIC connection.
func (p *PendingSession) Conns(ctx context.Context) (*streams.QuicConnection, *streams.QuicConnection, error) {
	select {
	case <-p.ready:
	case <-p.done:
		return nil, nil, errors.New("session closed before provider connected")
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("context done: %w", ctx.Err())
	}

	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()

	session := mux.New(conn)

	return &streams.QuicConnection{Connection: session.Conn(mux.KindChannel)},
		&streams.QuicConnection{Connection: session.Conn(mux.KindTransport)},
		nil
}

// Close ends the session: it stops waiting for the provider and closes its connection.
func (p *PendingSession) Close() error {
	p.listener.forget(p.token)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	conn := p.conn
	close(p.done)
	p.mu.Unlock()

	if conn != nil {
		return conn.CloseWithError(0, "session closed")
	}

	return nil
}

func (p *PendingSession) deliver(conn *quic.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		_ = conn.CloseWithError(errCodeNoSession, "session closed")
		return
	}

	p.conn = conn
	close(p.ready)
}
