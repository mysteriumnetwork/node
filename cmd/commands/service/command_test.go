/*
 * Copyright (C) 2017 The "MysteriumNetwork/node" Authors.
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

package service

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/tequilapi/client"
)

func TestStartupFailuresPreserveServiceSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	cfg := config.NewConfig()
	require.NoError(t, cfg.LoadUserConfig(path))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/services?ignore_user_config=true" {
			t.Errorf("unexpected startup request: %s %s", r.Method, r.URL)
		}
		http.Error(w, "service exited", http.StatusInternalServerError)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	selected := strings.Split(config.FlagActiveServices.Value, ",")
	sc := &serviceCommand{
		tequilapi:    client.NewClient(addr.IP.String(), addr.Port),
		errorChannel: make(chan error, len(selected)),
	}
	require.NoError(t, sc.startConfiguredServices(cfg, "provider", selected))
	for range selected {
		select {
		case err := <-sc.errorChannel:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("missing startup error")
		}
	}

	reloaded := config.NewConfig()
	require.NoError(t, reloaded.LoadUserConfig(path))
	require.Equal(t, config.FlagActiveServices.Value, reloaded.GetString(config.FlagActiveServices.Name))
}

func TestSaveServiceSelectionKeepsOperatorChoices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("active-services = 'scraping,monitoring'\n"), 0600))
	cfg := config.NewConfig()
	require.NoError(t, cfg.LoadUserConfig(path))

	saveServiceSelection(cfg, []string{"wireguard", "dvpn", "scraping", "quic_scraping", "dvpn", "monitoring"})

	reloaded := config.NewConfig()
	require.NoError(t, reloaded.LoadUserConfig(path))
	require.Equal(t, "wireguard,dvpn,scraping,monitoring", reloaded.GetString(config.FlagActiveServices.Name))
}
