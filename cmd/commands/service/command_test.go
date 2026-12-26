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

func TestChangesDuringIdentityUnlockAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	previous := config.Current
	defer func() { config.Current = previous }()
	config.Current = config.NewConfig()
	require.NoError(t, config.Current.LoadUserConfig(path))
	config.Current.SetCLI(config.FlagActiveServices.Name, "wireguard, noop,")
	saved := func(flag cli.StringFlag) string {
		cfg := config.NewConfig()
		if err := cfg.LoadUserConfig(path); err != nil {
			t.Error(err)
		}
		return cfg.GetString(flag.Name)
	}

	// The API can already start services and change settings while the identity is being unlocked.
	var savedBeforeUnlock, versionBeforeUnlock string
	started := make(chan contract.ServiceStartRequest, 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identities/current" {
			savedBeforeUnlock = saved(config.FlagActiveServices)
			versionBeforeUnlock = saved(config.FlagNodeVersion)
			config.Current.SetUser(config.FlagActiveServices.Name, savedBeforeUnlock+",scraping")
			config.Current.SetUser(config.FlagWireguardAccessPolicies.Name, "verified")
			if err := config.Current.SaveUserConfig(); err != nil {
				t.Error(err)
			}
			_, _ = w.Write([]byte(`{"id":"0x1"}`))
			return
		}
		var request contract.ServiceStartRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.AccessPolicies == nil || r.RequestURI != "/services?ignore_user_config=true" {
			t.Errorf("unexpected startup request: %s %s %+v, %v", r.Method, r.RequestURI, request, err)
			return
		}
		started <- request
		// A failed start does not change the selection either.
		http.Error(w, "service exited", http.StatusInternalServerError)
	}))
	defer server.Close()
	addr := server.Listener.Addr().(*net.TCPAddr)
	api := client.NewClient(addr.IP.String(), addr.Port)
	sc := &serviceCommand{tequilapi: api, errorChannel: make(chan error, 5)}
	broker := nats.StartConnectionMock()
	defer broker.Close()

	result := make(chan error, 1)
	go func() {
		result <- sc.Run(cli.NewContext(cli.NewApp(), flag.NewFlagSet("test", flag.ContinueOnError), nil), control.NewControlPlane(broker, api))
	}()
	policies := map[string][]string{"wireguard": {"verified"}, "noop": {}, "dvpn": {"mysterium"}, "monitoring": {"mysterium"}}
	for len(policies) > 0 {
		select {
		case request := <-started:
			require.Equal(t, "0x1", request.ProviderID)
			require.Equal(t, policies[request.Type], request.AccessPolicies.IDs, request.Type)
			delete(policies, request.Type)
		case <-time.After(5 * time.Second):
			t.Fatal("missing startup request")
		}
	}
	select {
	case err := <-result:
		require.ErrorContains(t, err, "failed to run service")
	case <-time.After(5 * time.Second):
		t.Fatal("missing startup error")
	}
	server.Close()
	require.Empty(t, started, "a service was started twice")
	require.Equal(t, "wireguard,noop,dvpn,monitoring", savedBeforeUnlock)
	require.Equal(t, metadata.BuildNumber, versionBeforeUnlock)
	require.Equal(t, "wireguard,noop,dvpn,monitoring,scraping", saved(config.FlagActiveServices))
}
