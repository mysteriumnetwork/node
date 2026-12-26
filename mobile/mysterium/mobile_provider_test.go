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

package mysterium

import (
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/discovery/proposal"
	"github.com/mysteriumnetwork/node/core/location/locationstate"
	"github.com/mysteriumnetwork/node/core/policy/localcopy"
	"github.com/mysteriumnetwork/node/core/service"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/p2p"
	"github.com/mysteriumnetwork/node/services"
	"github.com/mysteriumnetwork/node/tequilapi/endpoints"
	"github.com/mysteriumnetwork/node/utils/netutil"
)

type providerIdentity struct{}

func (providerIdentity) UseOrCreate(string, string, int64) (identity.Identity, error) {
	return identity.FromAddress("0x1"), nil
}
func (providerIdentity) SetDefault(string) error { return nil }

type providerLocation struct{ err error }

func (l *providerLocation) DetectLocation() (locationstate.Location, error) {
	return locationstate.Location{}, l.err
}

type providerListener struct{}

func (providerListener) GetContact() market.Contact { return market.Contact{} }
func (providerListener) Listen(identity.Identity, string, func(p2p.Channel)) (func(), error) {
	return func() {}, nil
}

type providerDiscovery struct{}

func (providerDiscovery) Start(identity.Identity, func() market.ServiceProposal) {}
func (providerDiscovery) Stop()                                                  {}
func (providerDiscovery) Wait()                                                  {}

type providerService struct{ stopped chan struct{} }

func (s *providerService) Serve(*service.Instance) error { <-s.stopped; return nil }
func (s *providerService) Stop() error                   { close(s.stopped); return nil }
func (s *providerService) ProvideConfig(string, json.RawMessage, p2p.ServiceConn) (*service.ConfigParams, error) {
	return nil, errors.New("no sessions in this test")
}

type providerPrices struct{}

func (providerPrices) Proposal(market.ProposalID) (*proposal.PricedServiceProposal, error) {
	return nil, nil
}
func (providerPrices) Proposals(*proposal.Filter) ([]proposal.PricedServiceProposal, error) {
	return nil, nil
}
func (providerPrices) Countries(*proposal.Filter) (map[string]int, error) { return nil, nil }
func (providerPrices) EnrichProposalWithPrice(in market.ServiceProposal) (proposal.PricedServiceProposal, error) {
	return proposal.PricedServiceProposal{ServiceProposal: in, Price: market.Price{PricePerHour: big.NewInt(1), PricePerGiB: big.NewInt(1)}}, nil
}

// testProvider has real service and settings code. Only the services themselves and the network are replaced.
type testProvider struct {
	*MobileNode
	t       *testing.T
	path    string
	network *providerLocation
	api     *gin.Engine
}

func newTestProvider(t *testing.T, settings string) *testProvider {
	logNetworkStats, current := netutil.LogNetworkStats, config.Current
	t.Cleanup(func() { netutil.LogNetworkStats, config.Current = logNetworkStats, current })
	netutil.LogNetworkStats = func() {}

	p := &testProvider{t: t, path: filepath.Join(t.TempDir(), "config.toml")}
	require.NoError(t, os.WriteFile(p.path, []byte(settings), 0600))
	p.restartApp()
	return p
}

// restartApp keeps nothing but the settings file.
func (p *testProvider) restartApp() {
	config.Current = config.NewConfig()
	config.Current.SetDefault(config.FlagActiveServices.Name, "scraping")
	require.NoError(p.t, config.Current.LoadUserConfig(p.path))

	registry := service.NewRegistry()
	for _, serviceType := range []string{"scraping", "quic_scraping", "data_transfer", "dvpn", "monitoring"} {
		registry.Register(serviceType, func(service.Options) (service.Service, error) {
			return &providerService{stopped: make(chan struct{})}, nil
		})
	}
	p.network = &providerLocation{}
	p.MobileNode = &MobileNode{
		identitySelector: providerIdentity{},
		servicesManager: service.NewManager(registry, func() service.Discovery { return providerDiscovery{} }, mocks.NewEventBus(),
			localcopy.NewOracle(nil, "", time.Hour, false), nil, providerListener{}, nil, nil, p.network),
	}
	p.api = gin.New()
	require.NoError(p.t, endpoints.AddRoutesForService(p.servicesManager, services.JSONParsersByType, providerPrices{}, true)(p.api))
}

func (p *testProvider) request(method, path, body string) int {
	resp := httptest.NewRecorder()
	p.api.ServeHTTP(resp, httptest.NewRequest(method, path, strings.NewReader(body)))
	return resp.Code
}

// switchOn and switchOff do what the node page in the app does.
func (p *testProvider) switchOn(serviceType string) {
	require.Equal(p.t, http.StatusCreated, p.request(http.MethodPost, "/services", `{"provider_id":"0x1","type":"`+serviceType+`"}`))
}

func (p *testProvider) switchOff(serviceType string) {
	for _, instance := range p.servicesManager.List(false) {
		if instance.Type == serviceType {
			require.Equal(p.t, http.StatusAccepted, p.request(http.MethodDelete, "/services/"+string(instance.ID), ""))
			return
		}
	}
	p.t.Fatalf("%s is not running", serviceType)
}

func (p *testProvider) requireRunning(want ...string) {
	p.t.Helper()
	var running []string
	for _, instance := range p.servicesManager.List(false) {
		running = append(running, instance.Type)
	}
	slices.Sort(running)
	require.Equal(p.t, want, running)
}

func (p *testProvider) requireSaved(active string) {
	p.t.Helper()
	saved := config.NewConfig()
	require.NoError(p.t, saved.LoadUserConfig(p.path))
	require.Equal(p.t, active, saved.GetUserConfig()[config.FlagActiveServices.Name])
	require.NotContains(p.t, saved.GetUserConfig(), config.FlagStoppedServices.Name)
}

func TestProviderKeepsItsServices(t *testing.T) {
	const all = "scraping,dvpn,data_transfer"
	p := newTestProvider(t, "active-services = '"+all+"'")

	p.network.err = errors.New("no network")
	p.StartProvider()
	p.requireRunning()
	p.StopProvider()
	p.StopProvider()
	p.requireSaved(all)

	p.network.err = nil
	p.StartProvider()
	p.requireRunning("data_transfer", "dvpn", "scraping")
	p.StopProvider()
	p.requireRunning()
	p.requireSaved(all)
}

func TestProviderStopsTheOthersWhenMonitoringRuns(t *testing.T) {
	p := newTestProvider(t, "active-services = 'scraping,dvpn'")
	p.StartProvider()
	p.switchOn("monitoring")
	p.StopProvider()
	p.StartProvider()
	for i := 0; i < 5; i++ {
		// Monitoring cannot be stopped. It must not keep the others running.
		p.StopProvider()
		p.requireRunning("monitoring")
		p.requireSaved("scraping,dvpn")
		p.StartProvider()
		p.requireRunning("dvpn", "monitoring", "scraping")
		p.requireSaved("scraping,dvpn")
	}

	// It runs only until the app is restarted, even if it is the only service that is still selected.
	p.switchOff("scraping")
	p.switchOff("dvpn")
	config.Current.SetUser(config.FlagActiveServices.Name, "monitoring")
	require.NoError(t, config.Current.SaveUserConfig())
	p.restartApp()
	p.StartProvider()
	p.requireRunning()
	p.requireSaved("")
}

func TestProviderKeepsServicesSwitchedThroughTheAPI(t *testing.T) {
	p := newTestProvider(t, "active-services = 'scraping,dvpn'")
	p.StartProvider()
	p.switchOff("dvpn")
	p.requireSaved("scraping")
	p.StopProvider()
	p.StartProvider()
	p.requireRunning("scraping")

	p.switchOn("data_transfer")
	p.restartApp()
	p.StartProvider()
	p.requireRunning("data_transfer", "scraping")

	// A switch while the provider is stopped changes only that service.
	p.StopProvider()
	p.switchOn("data_transfer")
	p.switchOff("data_transfer")
	p.switchOn("dvpn")
	p.StartProvider()
	p.requireRunning("dvpn", "scraping")

	// Nothing is selected any more. This is not a first run.
	p.switchOff("scraping")
	p.switchOff("dvpn")
	p.requireSaved("")
	p.StopProvider()
	p.StartProvider()
	p.requireRunning()
	p.restartApp()
	p.StartProvider()
	p.requireRunning()
}

func TestProviderKeepsTheQUICCompanionWithScraping(t *testing.T) {
	p := newTestProvider(t, "active-services = 'dvpn'")
	p.StartProvider()
	p.switchOn("scraping")
	p.requireRunning("dvpn", "quic_scraping", "scraping")
	p.requireSaved("dvpn,scraping,quic_scraping")

	// Android can end the app without a call of StopProvider.
	p.restartApp()
	p.StartProvider()
	p.requireRunning("dvpn", "quic_scraping", "scraping")
	p.StopProvider()
	p.requireRunning()
	p.StartProvider()
	p.requireRunning("dvpn", "quic_scraping", "scraping")
	for _, instance := range p.servicesManager.List(false) {
		require.NotEmpty(t, instance.Proposal.AccessPolicies, "%s must not be open to everyone", instance.Type)
	}

	p.switchOff("dvpn")
	p.requireSaved("scraping,quic_scraping")
	p.switchOff("scraping")
	p.requireSaved("")
	p.switchOn("dvpn")
	p.StopProvider()
	p.restartApp()
	p.StartProvider()
	p.requireRunning("dvpn")

	p.switchOn("scraping")
	p.switchOff("quic_scraping")
	p.requireSaved("dvpn,scraping")
	p.StopProvider()
	p.StartProvider()
	p.requireRunning("dvpn", "scraping")
}

func TestStartProviderSelection(t *testing.T) {
	tests := []struct{ name, settings, active string }{
		{"first run", "", "scraping"},
		{"stopped by an earlier version", "active-services = ''\nstopped-services = 'dvpn,data_transfer'", "dvpn,data_transfer"},
		{"left over from an earlier version", "active-services = 'dvpn'\nstopped-services = 'data_transfer'", "dvpn"},
		{"selection lost by an earlier version", "active-services = ''\nstopped-services = ''", "scraping"},
		{"nothing selected in an earlier version", "active-services = ''\nstopped-services = ''\n[terms]\nprovider-agreed = true", ""},
		{"everything switched off", "active-services = ''", ""},
		{"only monitoring left", "active-services = 'monitoring'", ""},
		{"only monitoring active in an earlier version", "active-services = 'monitoring'\nstopped-services = ''", ""},
		{"only monitoring stopped by an earlier version", "active-services = ''\nstopped-services = 'monitoring'", ""},
		{"everything but monitoring switched off in an earlier version", "active-services = 'monitoring'\nstopped-services = 'dvpn'", ""},
		{"stopped with monitoring by an earlier version", "active-services = ''\nstopped-services = 'dvpn,monitoring'", "dvpn"},
		{"monitoring in the list twice", "active-services = 'monitoring, dvpn,monitoring'\nstopped-services = ''", "dvpn"},
		{"unsupported on mobile", "active-services = 'wireguard,dvpn,unknown,data_transfer'", "wireguard,dvpn,unknown,data_transfer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestProvider(t, tt.settings)
			p.StopProvider()
			p.StartProvider()
			p.requireSaved(tt.active)
			for _, serviceType := range []string{"scraping", "dvpn", "data_transfer"} {
				runs := slices.ContainsFunc(p.servicesManager.List(false), func(i *service.Instance) bool { return i.Type == serviceType })
				require.Equal(t, strings.Contains(tt.active, serviceType), runs, serviceType)
			}
		})
	}
}
