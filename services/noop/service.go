/*
 * Copyright (C) 2018 The "MysteriumNetwork/node" Authors.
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

package noop

import (
	"encoding/json"
	"sync"

	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/core/service"
	"github.com/mysteriumnetwork/node/p2p"
)

// ErrAlreadyStarted is the error we return when the start is called multiple times
var ErrAlreadyStarted = errors.New("service already started")

// NewManager creates new instance of Noop service
func NewManager() *Manager {
	return &Manager{done: make(chan struct{})}
}

// Manager represents entrypoint for Noop service
type Manager struct {
	done     chan struct{}
	stopOnce sync.Once
}

// ProvideConfig provides the session configuration
func (manager *Manager) ProvideConfig(_ string, _ json.RawMessage, _ p2p.ServiceConn) (*service.ConfigParams, error) {
	return &service.ConfigParams{}, nil
}

// Serve starts service - does block
func (manager *Manager) Serve(instance *service.Instance) error {
	log.Info().Msg("Noop service started successfully")
	<-manager.done
	return nil
}

// Stop stops service
func (manager *Manager) Stop() error {
	manager.stopOnce.Do(func() { close(manager.done) })
	log.Info().Msg("Noop service stopped")
	return nil
}
