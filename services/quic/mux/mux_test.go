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

package mux

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionRoutesStreamsByKind(t *testing.T) {
	serverConn, clientConn := connPair(t)
	consumer, provider := New(serverConn), New(clientConn)

	// The provider opens channel streams; the consumer opens transport streams.
	sendOn(t, provider.Conn(KindChannel), "channel message")
	sendOn(t, consumer.Conn(KindTransport), "transport request")
	sendOn(t, provider.Conn(KindTransport), "transport from provider")

	assert.Equal(t, "channel message", acceptAndRead(t, consumer.Conn(KindChannel)))
	assert.Equal(t, "transport request", acceptAndRead(t, provider.Conn(KindTransport)))
	assert.Equal(t, "transport from provider", acceptAndRead(t, consumer.Conn(KindTransport)))
	assertNoStream(t, consumer.Conn(KindChannel))
}

func TestSessionStreamsCarryReplies(t *testing.T) {
	serverConn, clientConn := connPair(t)
	consumer, provider := New(serverConn), New(clientConn)

	stream, err := consumer.Conn(KindTransport).OpenStream()
	require.NoError(t, err)
	_, err = stream.Write([]byte("ping"))
	require.NoError(t, err)

	accepted, err := provider.Conn(KindTransport).AcceptStream(testContext(t))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(accepted, buf)
	require.NoError(t, err)
	_, err = accepted.Write([]byte("pong"))
	require.NoError(t, err)

	_, err = io.ReadFull(stream, buf)
	require.NoError(t, err)
	assert.Equal(t, "pong", string(buf))
}

func TestSessionResetsStreamOfUnknownKind(t *testing.T) {
	serverConn, clientConn := connPair(t)
	consumer := New(serverConn)

	stream, err := clientConn.OpenStream()
	require.NoError(t, err)
	_, err = stream.Write([]byte{9, 'x'})
	require.NoError(t, err)

	_, err = stream.Read(make([]byte, 1))
	var streamErr *quic.StreamError
	require.True(t, errors.As(err, &streamErr), "got %v", err)
	assert.Equal(t, errCodeBadStream, streamErr.ErrorCode)
	assertNoStream(t, consumer.Conn(KindChannel))
	assertNoStream(t, consumer.Conn(KindTransport))
}

func TestAcceptStreamEndsWithConnection(t *testing.T) {
	serverConn, clientConn := connPair(t)
	consumer := New(serverConn)

	require.NoError(t, clientConn.CloseWithError(0, "bye"))

	_, err := consumer.Conn(KindChannel).AcceptStream(context.Background())
	assert.Error(t, err)
}

func TestClosingLogicalConnClosesSession(t *testing.T) {
	serverConn, clientConn := connPair(t)
	consumer, provider := New(serverConn), New(clientConn)

	require.NoError(t, consumer.Conn(KindTransport).CloseWithError(0, "session over"))

	select {
	case <-provider.Conn(KindChannel).Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("provider's channel connection stayed open")
	}
}

func sendOn(t *testing.T, conn interface {
	OpenStream() (*quic.Stream, error)
}, msg string) {
	t.Helper()

	stream, err := conn.OpenStream()
	require.NoError(t, err)
	_, err = stream.Write([]byte(msg))
	require.NoError(t, err)
	require.NoError(t, stream.Close())
}

func acceptAndRead(t *testing.T, conn interface {
	AcceptStream(context.Context) (*quic.Stream, error)
}) string {
	t.Helper()

	stream, err := conn.AcceptStream(testContext(t))
	require.NoError(t, err)
	b, err := io.ReadAll(stream)
	require.NoError(t, err)

	return string(b)
}

func assertNoStream(t *testing.T, conn interface {
	AcceptStream(context.Context) (*quic.Stream, error)
}) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := conn.AcceptStream(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func connPair(t *testing.T) (*quic.Conn, *quic.Conn) {
	t.Helper()

	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{testCertificate(t)},
		NextProtos:   []string{"test"},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	clientConn, err := quic.DialAddr(testContext(t), listener.Addr().String(), &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"test"},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientConn.CloseWithError(0, "") })

	serverConn, err := listener.Accept(testContext(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverConn.CloseWithError(0, "") })

	return serverConn, clientConn
}

func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
