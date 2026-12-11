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

// Package mux carries the p2p channel and the service transport of a session over one
// QUIC connection. Every stream starts with one byte naming the logical connection it
// belongs to, so each side can keep treating them as two separate connections.
package mux

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	qc "github.com/mysteriumnetwork/node/services/quic/quic"
)

// Kind names a logical connection.
type Kind byte

const (
	// KindChannel carries p2p channel messages.
	KindChannel Kind = 1
	// KindTransport carries the service traffic.
	KindTransport Kind = 2
)

// errCodeBadStream resets a stream whose first byte does not name a known kind.
const errCodeBadStream quic.StreamErrorCode = 1

// kindReadTimeout bounds the wait for a stream's first byte, so a peer cannot hold a
// stream open without naming it.
const kindReadTimeout = 10 * time.Second

// acceptQueueSize is how many streams of one kind may wait for AcceptStream.
const acceptQueueSize = 64

// Session splits one QUIC connection into the logical connections of a session.
type Session struct {
	conn   qc.Connection
	queues map[Kind]chan *quic.Stream
}

// New starts routing the streams the peer opens on conn. Streams the peer opens before
// New is called wait in quic-go until they are accepted here.
func New(conn qc.Connection) *Session {
	s := &Session{
		conn: conn,
		queues: map[Kind]chan *quic.Stream{
			KindChannel:   make(chan *quic.Stream, acceptQueueSize),
			KindTransport: make(chan *quic.Stream, acceptQueueSize),
		},
	}

	go s.acceptLoop()

	return s
}

// Conn returns the logical connection of the given kind. Closing it closes the whole
// QUIC connection, which ends the session for both logical connections.
func (s *Session) Conn(kind Kind) qc.Connection {
	return &logicalConn{session: s, kind: kind}
}

func (s *Session) acceptLoop() {
	ctx := s.conn.Context()
	for {
		stream, err := s.conn.AcceptStream(ctx)
		if err != nil {
			return
		}

		go s.route(ctx, stream)
	}
}

func (s *Session) route(ctx context.Context, stream *quic.Stream) {
	kind, err := readKind(stream)
	if err != nil {
		stream.CancelRead(errCodeBadStream)
		stream.CancelWrite(errCodeBadStream)
		return
	}

	queue, ok := s.queues[kind]
	if !ok {
		stream.CancelRead(errCodeBadStream)
		stream.CancelWrite(errCodeBadStream)
		return
	}

	select {
	case queue <- stream:
	case <-ctx.Done():
		stream.CancelRead(errCodeBadStream)
		stream.CancelWrite(errCodeBadStream)
	}
}

func readKind(stream *quic.Stream) (Kind, error) {
	if err := stream.SetReadDeadline(time.Now().Add(kindReadTimeout)); err != nil {
		return 0, err
	}

	var b [1]byte
	if _, err := io.ReadFull(stream, b[:]); err != nil {
		return 0, err
	}

	if err := stream.SetReadDeadline(time.Time{}); err != nil {
		return 0, err
	}

	return Kind(b[0]), nil
}

type logicalConn struct {
	session *Session
	kind    Kind
}

var _ qc.Connection = (*logicalConn)(nil)

// AcceptStream returns the next stream of this kind opened by the peer.
func (c *logicalConn) AcceptStream(ctx context.Context) (*quic.Stream, error) {
	connCtx := c.session.conn.Context()
	select {
	case stream := <-c.session.queues[c.kind]:
		return stream, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-connCtx.Done():
		return nil, context.Cause(connCtx)
	}
}

// OpenStream opens a stream and names its kind, which makes the stream visible to the peer.
func (c *logicalConn) OpenStream() (*quic.Stream, error) {
	stream, err := c.session.conn.OpenStream()
	if err != nil {
		return nil, err
	}

	if _, err := stream.Write([]byte{byte(c.kind)}); err != nil {
		stream.CancelRead(errCodeBadStream)
		stream.CancelWrite(errCodeBadStream)
		return nil, err
	}

	return stream, nil
}

func (c *logicalConn) LocalAddr() net.Addr {
	return c.session.conn.LocalAddr()
}

func (c *logicalConn) RemoteAddr() net.Addr {
	return c.session.conn.RemoteAddr()
}

func (c *logicalConn) CloseWithError(code quic.ApplicationErrorCode, msg string) error {
	return c.session.conn.CloseWithError(code, msg)
}

func (c *logicalConn) Context() context.Context {
	return c.session.conn.Context()
}

func (c *logicalConn) ConnectionState() quic.ConnectionState {
	return c.session.conn.ConnectionState()
}
