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
	"crypto/tls"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// certCheckInterval limits how often a handshake looks at the certificate file.
const certCheckInterval = time.Minute

// certReloader serves a certificate from disk and reads it again after the file
// changes, so a renewed certificate reaches a listener that outlives it.
type certReloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	modTime time.Time
	checked time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	if err := r.load(); err != nil {
		return nil, err
	}

	return r, nil
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if time.Since(r.checked) < certCheckInterval {
		return r.cert, nil
	}
	r.checked = time.Now()

	info, err := os.Stat(r.certFile)
	if err != nil || info.ModTime().Equal(r.modTime) {
		return r.cert, nil
	}

	if err := r.loadLocked(); err != nil {
		log.Warn().Err(err).Msg("Could not reload QUIC certificate, keeping the previous one")
	}

	return r.cert, nil
}

func (r *certReloader) load() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.checked = time.Now()
	return r.loadLocked()
}

func (r *certReloader) loadLocked() error {
	info, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("failed to stat certificate: %w", err)
	}

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("failed to load certificates: %w", err)
	}

	r.cert = &cert
	r.modTime = info.ModTime()

	return nil
}
