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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	node_config "github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/p2p/compat"
	qc "github.com/mysteriumnetwork/node/services/quic/quic"
)

const testQUICDomain = "node.example.com"

func TestStartQUICSession_SharesPortWithProvidersThatSupportIt(t *testing.T) {
	setTestQUICConfig(t)
	m := &dialer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first, firstURL, err := m.startQUICSession(ctx, compat.Compatibility)
	require.NoError(t, err)
	defer first.Close()
	second, secondURL, err := m.startQUICSession(ctx, compat.Compatibility)
	require.NoError(t, err)
	defer second.Close()
	t.Cleanup(func() { m.quicSessions.Close() })

	firstAddr, firstToken, ok := qc.ParseSessionURL(firstURL)
	require.True(t, ok, firstURL)
	secondAddr, secondToken, ok := qc.ParseSessionURL(secondURL)
	require.True(t, ok, secondURL)

	assert.Equal(t, net.JoinHostPort(testQUICDomain, strconv.Itoa(m.quicSessions.Port())), firstAddr)
	assert.Equal(t, firstAddr, secondAddr)
	assert.NotEqual(t, firstToken, secondToken)
}

func TestStartQUICSession_GivesOlderProviderItsOwnPort(t *testing.T) {
	setTestQUICConfig(t)
	m := &dialer{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first, firstURL, err := m.startQUICSession(ctx, 2)
	require.NoError(t, err)
	defer first.Close()
	second, secondURL, err := m.startQUICSession(ctx, 2)
	require.NoError(t, err)
	defer second.Close()

	_, _, ok := qc.ParseSessionURL(firstURL)
	assert.False(t, ok, firstURL)
	host, firstPort, err := net.SplitHostPort(firstURL)
	require.NoError(t, err)
	assert.Equal(t, testQUICDomain, host)
	_, secondPort, err := net.SplitHostPort(secondURL)
	require.NoError(t, err)
	assert.NotEqual(t, firstPort, secondPort)
	assert.Nil(t, m.quicSessions)
}

func setTestQUICConfig(t *testing.T) {
	t.Helper()

	certFile, keyFile := writeTestCertFiles(t)
	settings := map[string]string{
		node_config.FlagQUICCert.Name:   certFile,
		node_config.FlagQUICKey.Name:    keyFile,
		node_config.FlagQUICDomain.Name: testQUICDomain,
	}
	for key, value := range settings {
		node_config.Current.SetUser(key, value)
	}
	t.Cleanup(func() {
		for key := range settings {
			node_config.Current.RemoveUser(key)
		}
	})
}

func writeTestCertFiles(t *testing.T) (string, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{testQUICDomain},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))

	return certFile, keyFile
}
