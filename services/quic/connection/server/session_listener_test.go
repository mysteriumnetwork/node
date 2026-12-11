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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/port"
	"github.com/mysteriumnetwork/node/services/quic/service/client"
	"github.com/mysteriumnetwork/node/services/quic/streams"
)

func TestSessionListener_JoinsProviderToItsSession(t *testing.T) {
	l, providerTLS := newTestSessionListener(t, nil)
	first, err := l.Expect()
	require.NoError(t, err)
	second, err := l.Expect()
	require.NoError(t, err)

	providerChannel, providerTransport, err := client.DialSession(testContext(t), l.addr(), second.Token(), providerTLS)
	require.NoError(t, err)

	channel, transport, err := second.Conns(testContext(t))
	require.NoError(t, err)

	// The consumer sends requests on the transport, the provider messages on the channel.
	assert.Equal(t, "CONNECT example.com:443", exchange(t, transport, providerTransport, "CONNECT example.com:443"))
	assert.Equal(t, "invoice", exchange(t, providerChannel, channel, "invoice"))

	// The other session is still waiting for its own provider.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _, err = first.Conns(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestSessionListener_SharesOnePortFromPool(t *testing.T) {
	portRange := port.Range{Start: 44000, End: 44100}
	l, _ := newTestSessionListener(t, port.NewFixedRangePool(portRange))

	assert.GreaterOrEqual(t, l.Port(), portRange.Start)
	assert.LessOrEqual(t, l.Port(), portRange.End)
}

func TestSessionListener_RejectsUnknownToken(t *testing.T) {
	l, providerTLS := newTestSessionListener(t, nil)

	channel, _, err := client.DialSession(testContext(t), l.addr(), "0123456789abcdef0123456789abcdef", providerTLS)
	require.NoError(t, err)

	assertClosedByConsumer(t, channel)
}

func TestSessionListener_TokenAdmitsOneConnection(t *testing.T) {
	l, providerTLS := newTestSessionListener(t, nil)
	pending, err := l.Expect()
	require.NoError(t, err)

	_, _, err = client.DialSession(testContext(t), l.addr(), pending.Token(), providerTLS)
	require.NoError(t, err)
	_, _, err = pending.Conns(testContext(t))
	require.NoError(t, err)

	intruder, _, err := client.DialSession(testContext(t), l.addr(), pending.Token(), providerTLS)
	require.NoError(t, err)

	assertClosedByConsumer(t, intruder)
}

func TestPendingSession_CloseBeforeProviderConnects(t *testing.T) {
	l, providerTLS := newTestSessionListener(t, nil)
	pending, err := l.Expect()
	require.NoError(t, err)

	require.NoError(t, pending.Close())

	_, _, err = pending.Conns(testContext(t))
	assert.ErrorContains(t, err, "session closed")

	late, _, err := client.DialSession(testContext(t), l.addr(), pending.Token(), providerTLS)
	require.NoError(t, err)
	assertClosedByConsumer(t, late)
}

func TestPendingSession_CloseEndsProviderConnection(t *testing.T) {
	l, providerTLS := newTestSessionListener(t, nil)
	pending, err := l.Expect()
	require.NoError(t, err)

	providerChannel, _, err := client.DialSession(testContext(t), l.addr(), pending.Token(), providerTLS)
	require.NoError(t, err)
	_, _, err = pending.Conns(testContext(t))
	require.NoError(t, err)

	require.NoError(t, pending.Close())

	select {
	case <-providerChannel.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("provider connection stayed open after the session closed")
	}
}

func TestCertReloader_ServesRenewedCertificate(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")

	writeCertFiles(t, certFile, keyFile, 1)
	r, err := newCertReloader(certFile, keyFile)
	require.NoError(t, err)
	assert.Equal(t, int64(1), serialOf(t, r))

	writeCertFiles(t, certFile, keyFile, 2)
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(certFile, future, future))

	// Until the check interval passes the cached certificate is served.
	assert.Equal(t, int64(1), serialOf(t, r))

	r.mu.Lock()
	r.checked = time.Time{}
	r.mu.Unlock()
	assert.Equal(t, int64(2), serialOf(t, r))
}

func TestCertReloader_KeepsCertificateWhenRenewalIsBroken(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")

	writeCertFiles(t, certFile, keyFile, 1)
	r, err := newCertReloader(certFile, keyFile)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(certFile, []byte("not a certificate"), 0o600))
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(certFile, future, future))
	r.mu.Lock()
	r.checked = time.Time{}
	r.mu.Unlock()

	assert.Equal(t, int64(1), serialOf(t, r))
}

func (l *SessionListener) addr() string {
	return net.JoinHostPort("127.0.0.1", fmt.Sprint(l.Port()))
}

func newTestSessionListener(t *testing.T, pool port.ServicePortSupplier) (*SessionListener, *tls.Config) {
	t.Helper()

	cert, roots := testCertificate(t, 1)
	l, err := NewSessionListener(pool, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	})
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })

	return l, &tls.Config{RootCAs: roots}
}

// exchange sends msg on a new stream of from and returns what to accepts and echoes back.
func exchange(t *testing.T, from, to *streams.QuicConnection, msg string) string {
	t.Helper()

	stream, err := from.OpenStream()
	require.NoError(t, err)
	_, err = stream.Write([]byte(msg))
	require.NoError(t, err)

	accepted, err := to.AcceptStream(testContext(t))
	require.NoError(t, err)
	buf := make([]byte, len(msg))
	_, err = io.ReadFull(accepted, buf)
	require.NoError(t, err)
	_, err = accepted.Write(buf)
	require.NoError(t, err)

	reply := make([]byte, len(msg))
	_, err = io.ReadFull(stream, reply)
	require.NoError(t, err)

	return string(reply)
}

func assertClosedByConsumer(t *testing.T, conn *streams.QuicConnection) {
	t.Helper()

	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not close the connection")
	}

	var appErr *quic.ApplicationError
	require.True(t, errors.As(context.Cause(conn.Context()), &appErr), "got %v", context.Cause(conn.Context()))
	assert.Equal(t, errCodeNoSession, appErr.ErrorCode)
	assert.True(t, appErr.Remote)
}

func serialOf(t *testing.T, r *certReloader) int64 {
	t.Helper()

	cert, err := r.GetCertificate(nil)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)

	return leaf.SerialNumber.Int64()
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func testCertificate(t *testing.T, serial int64) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(leaf)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}

func writeCertFiles(t *testing.T, certFile, keyFile string, serial int64) {
	t.Helper()

	cert, _ := testCertificate(t, serial)
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
}
