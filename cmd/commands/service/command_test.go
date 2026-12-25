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
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/mysteriumnetwork/node/communication/nats"
	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/control"
	"github.com/mysteriumnetwork/node/metadata"
	"github.com/mysteriumnetwork/node/tequilapi/client"
	"github.com/mysteriumnetwork/node/tequilapi/contract"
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
		var request contract.ServiceStartRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.ProviderID != "provider" || request.AccessPolicies == nil {
			t.Errorf("unexpected startup request: %+v, %v", request, err)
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
	saveServiceSelection(cfg, selected)
	requests, err := startRequests(selected)
	require.NoError(t, err)
	sc.startConfiguredServices("provider", requests)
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

func TestUnknownServiceIsNotSaved(t *testing.T) {
	const saved = "active-services = 'scraping,dvpn'\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(saved), 0600))
	previous := config.Current
	defer func() { config.Current = previous }()
	config.Current = config.NewConfig()
	require.NoError(t, config.Current.LoadUserConfig(path))
	config.Current.SetCLI(config.FlagActiveServices.Name, "scraping,dvnp")

	err := (&serviceCommand{}).Run(cli.NewContext(cli.NewApp(), flag.NewFlagSet("test", flag.ContinueOnError), nil), nil)
	require.ErrorContains(t, err, "dvnp")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, saved, string(content))
}

func TestSelectionIsSavedBeforeTheIdentityIsUnlocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("active-services = 'wireguard'\n"), 0600))
	previous := config.Current
	defer func() { config.Current = previous }()
	config.Current = config.NewConfig()
	require.NoError(t, config.Current.LoadUserConfig(path))

	// The API can start and stop services while the identity is being unlocked.
	var savedBeforeUnlock, versionBeforeUnlock string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identities/current" {
			cfg := config.NewConfig()
			if err := cfg.LoadUserConfig(path); err != nil {
				t.Error(err)
			}
			savedBeforeUnlock = cfg.GetString(config.FlagActiveServices.Name)
			versionBeforeUnlock = cfg.GetString(config.FlagNodeVersion.Name)
			_, _ = w.Write([]byte(`{"id":"0x1"}`))
			return
		}
		http.Error(w, "service exited", http.StatusInternalServerError)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	api := client.NewClient(addr.IP.String(), addr.Port)
	sc := &serviceCommand{tequilapi: api, errorChannel: make(chan error, 3)}
	broker := nats.StartConnectionMock()
	defer broker.Close()

	result := make(chan error, 1)
	go func() {
		result <- sc.Run(cli.NewContext(cli.NewApp(), flag.NewFlagSet("test", flag.ContinueOnError), nil), control.NewControlPlane(broker, api))
	}()
	select {
	case err := <-result:
		require.ErrorContains(t, err, "failed to run service")
	case <-time.After(5 * time.Second):
		t.Fatal("missing startup error")
	}
	require.Equal(t, "wireguard,dvpn,monitoring", savedBeforeUnlock)
	require.Equal(t, metadata.BuildNumber, versionBeforeUnlock)
}
