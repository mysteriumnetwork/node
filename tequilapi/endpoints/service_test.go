/*
 * Copyright (C) 2019 The "MysteriumNetwork/node" Authors.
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

package endpoints

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mysteriumnetwork/go-rest/apierror"
	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/discovery/proposal"
	"github.com/mysteriumnetwork/node/core/service"
	"github.com/mysteriumnetwork/node/core/service/servicestate"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	"github.com/mysteriumnetwork/node/market"
	"github.com/mysteriumnetwork/node/services"
	"github.com/mysteriumnetwork/node/tequilapi/contract"
	"github.com/stretchr/testify/assert"
)

var (
	mockServiceID             = service.ID("6ba7b810-9dad-11d1-80b4-00c04fd430c8")
	mockAccessPolicyServiceID = service.ID("6ba7b810-9dad-11d1-80b4-00c04fd430c9")
	mockProviderID            = identity.FromAddress("0xproviderid")
	mockServiceType           = "testprotocol"
	mockServiceOptions        = fancyServiceOptions{
		Foo: "bar",
	}
	mockAccessPolicyEndpoint = "https://some.domain/api/v1/lists/"
	mockProposal             = market.NewProposal(mockProviderID.Address, mockServiceType, market.NewProposalOpts{
		Location: &TestLocation,
		Quality:  &mockQuality,
	})
	ap = []market.AccessPolicy{
		{
			ID:     "verified-traffic",
			Source: fmt.Sprintf("%v%v", mockAccessPolicyEndpoint, "verified-traffic"),
		},
		{
			ID:     "0x0000000000000001",
			Source: fmt.Sprintf("%v%v", mockAccessPolicyEndpoint, "0x0000000000000001"),
		},
		{
			ID:     "dvpn-traffic",
			Source: fmt.Sprintf("%v%v", mockAccessPolicyEndpoint, "dvpn-traffic"),
		},
		{
			ID:     "12312312332132",
			Source: fmt.Sprintf("%v%v", mockAccessPolicyEndpoint, "12312312332132"),
		},
	}
	serviceTypeWithAccessPolicy  = "mockAccessPolicyService"
	mockProposalWithAccessPolicy = market.NewProposal(mockProviderID.Address, serviceTypeWithAccessPolicy, market.NewProposalOpts{
		Location:       &TestLocation,
		Quality:        &mockQuality,
		AccessPolicies: ap,
	})
	mockServiceRunning                 = service.NewInstance(mockProviderID, mockServiceType, mockServiceOptions, mockProposal, servicestate.Running, nil, nil, nil)
	mockServiceStopped                 = service.NewInstance(mockProviderID, mockServiceType, mockServiceOptions, mockProposal, servicestate.NotRunning, nil, nil, nil)
	mockServiceRunningWithAccessPolicy = service.NewInstance(mockProviderID, serviceTypeWithAccessPolicy, mockServiceOptions, mockProposalWithAccessPolicy, servicestate.Running, nil, nil, nil)
)

type fancyServiceOptions struct {
	Foo string `json:"foo"`
}

type mockServiceManager struct{}

func (sm *mockServiceManager) Start(_ identity.Identity, serviceType string, _ []string, _ service.Options) (service.ID, error) {
	if serviceType == serviceTypeWithAccessPolicy {
		return mockAccessPolicyServiceID, nil
	}
	return mockServiceID, nil
}
func (sm *mockServiceManager) Stop(id service.ID) error { return nil }
func (sm *mockServiceManager) Service(id service.ID) *service.Instance {
	if id == "6ba7b810-9dad-11d1-80b4-00c04fd430c8" {
		return mockServiceRunning
	}
	if id == mockAccessPolicyServiceID {
		return mockServiceRunningWithAccessPolicy
	}
	return nil
}
func (sm *mockServiceManager) List(includeAll bool) []*service.Instance {
	return []*service.Instance{
		mockServiceStopped,
	}
}
func (sm *mockServiceManager) ListAll() []*service.Instance {
	return []*service.Instance{mockServiceStopped}
}
func (sm *mockServiceManager) Kill() error { return nil }

var fakeOptionsParser = map[string]services.ServiceOptionsParser{
	"testprotocol": func(opts *json.RawMessage) (service.Options, error) {
		return nil, nil
	},
	serviceTypeWithAccessPolicy: func(opts *json.RawMessage) (service.Options, error) {
		return nil, nil
	},
	"errorprotocol": func(opts *json.RawMessage) (service.Options, error) {
		return nil, errors.New("error")
	},
}

func Test_AddRoutesForServiceAddsRoutes(t *testing.T) {
	router := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{
		priceToAdd: market.Price{
			PricePerHour: big.NewInt(500_000_000_000_000_000),
			PricePerGiB:  big.NewInt(1_000_000_000_000_000_000),
		},
	}, false)(router)
	assert.NoError(t, err)
	tests := []struct {
		method         string
		path           string
		body           string
		expectedStatus int
		expectedJSON   string
	}{
		{
			http.MethodGet,
			"/services",
			"",
			http.StatusOK,
			`[{
				"options": {"foo": "bar"},
				"provider_id": "0xproviderid",
				"type": "testprotocol",
				"status": "NotRunning"
			}]`,
		},
		{
			http.MethodPost,
			"/services?ignore_user_config=true",
			`{"provider_id": "node1", "type": "testprotocol"}`,
			http.StatusCreated,
			`{
				"id": "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
				"provider_id": "0xproviderid",
				"type": "testprotocol",
				"options": {"foo": "bar"},
				"status": "Running",
				"proposal": {
		            "format": "service-proposal/v3",
		            "compatibility": 3,
					"provider_id": "0xproviderid",
					"service_type": "testprotocol",
					"location": {
						"asn": 123,
						"country": "Lithuania",
						"city": "Vilnius"
					},
		            "quality": {
		              "quality": 2.0,
		              "latency": 50,
		              "bandwidth": 10,
		              "uptime": 20
		            },
					"price": {
					  "currency": "MYST",
					  "per_gib": 1000000000000000000,
					  "per_gib_tokens": {
						"ether": "1",
						"human": "1",
						"wei": "1000000000000000000"
					  },
					  "per_hour": 500000000000000000,
					  "per_hour_tokens": {
						"ether": "0.5",
						"human": "0.5",
						"wei": "500000000000000000"
					  }
					}
				}
			}`,
		},
		{
			http.MethodGet,
			"/services/6ba7b810-9dad-11d1-80b4-00c04fd430c8",
			"",
			http.StatusOK,
			`{
				"id": "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
				"provider_id": "0xproviderid",
				"type": "testprotocol",
				"options": {"foo": "bar"},
				"status": "Running",
				"proposal": {
		            "format": "service-proposal/v3",
		            "compatibility": 3,
					"provider_id": "0xproviderid",
					"service_type": "testprotocol",
					"location": {
						"asn": 123,
						"country": "Lithuania",
						"city": "Vilnius"
					},
		            "quality": {
		              "quality": 2.0,
		              "latency": 50,
		              "bandwidth": 10,
		              "uptime": 20
		            },
					"price": {
					  "currency": "MYST",
					  "per_gib": 1000000000000000000,
					  "per_gib_tokens": {
						"ether": "1",
						"human": "1",
						"wei": "1000000000000000000"
					  },
					  "per_hour": 500000000000000000,
					  "per_hour_tokens": {
						"ether": "0.5",
						"human": "0.5",
						"wei": "500000000000000000"
					  }
					}
				}
			}`,
		},
		{
			http.MethodDelete, "/services/6ba7b810-9dad-11d1-80b4-00c04fd430c8?ignore_user_config=true", "",
			http.StatusAccepted, "",
		},
		{
			http.MethodDelete, "/services/00000000-9dad-11d1-80b4-00c04fd43000", "",
			http.StatusNotFound, `{ "error": {"code":"not_found", "message":"Service not found"}, "path":"/services/00000000-9dad-11d1-80b4-00c04fd43000", "status":404 }`,
		},
	}

	for _, test := range tests {
		req := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)

		assert.Equal(t, test.expectedStatus, resp.Code)
		if test.expectedJSON != "" {
			assert.JSONEq(t, test.expectedJSON, resp.Body.String())
		} else {
			assert.Equal(t, "", resp.Body.String())
		}
	}
}

func Test_ServiceStartInvalidType(t *testing.T) {
	path := "/services"
	req := httptest.NewRequest(
		http.MethodPost,
		path,
		strings.NewReader(`{
			"type": "openvpn",
			"provider_id": "0x9edf75f870d87d2d1a69f0d950a99984ae955ee0",
			"options": {}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	apiErr := apierror.Parse(resp.Result())
	assert.Equal(t, "validation_failed", apiErr.Err.Code)
	assert.Contains(t, apiErr.Err.Fields, "type")
	assert.Equal(t, "invalid_value", apiErr.Err.Fields["type"].Code)
}

type exitedServiceManager struct{ mockServiceManager }

func (*exitedServiceManager) Service(service.ID) *service.Instance { return nil }

func Test_ServiceStart_ExitedDuringStartup(t *testing.T) {
	g := summonTestGin()
	err := AddRoutesForService(&exitedServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader(`{"provider_id":"node1","type":"testprotocol"}`))
	resp := httptest.NewRecorder()
	g.ServeHTTP(resp, req)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
	assert.Contains(t, resp.Body.String(), "Service exited during startup")
	assert.Contains(t, resp.Body.String(), contract.ErrCodeServiceStart)
}

// poolServiceManager keeps the running services and refuses to stop monitoring, like the real one.
type poolServiceManager struct {
	mockServiceManager
	mu        sync.Mutex
	started   int
	running   []*service.Instance
	failStart string // A service of this type cannot be started.
	failStop  string // Stopping a service of this type ends with an error.
	// Called once, to let another request go on in the middle of the current one.
	afterStop, afterList, afterLookup func()
}

func (m *poolServiceManager) Start(providerID identity.Identity, serviceType string, _ []string, _ service.Options) (service.ID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if serviceType == m.failStart {
		return "", errors.New("no network")
	}
	m.started++
	instance := service.NewInstance(providerID, serviceType, mockServiceOptions, mockProposal, servicestate.Running, nil, nil, nil)
	instance.ID = service.ID(fmt.Sprintf("%s-%d", serviceType, m.started))
	m.running = append(m.running, instance)
	return instance.ID, nil
}

func (m *poolServiceManager) Stop(id service.ID) error {
	if strings.HasPrefix(string(id), "monitoring") {
		return errors.New("monitoring keeps running")
	}
	m.mu.Lock()
	m.running = slices.DeleteFunc(m.running, func(instance *service.Instance) bool { return instance.ID == id })
	m.mu.Unlock()
	callOnce(&m.afterStop)
	if strings.HasPrefix(string(id), m.failStop+"-") {
		return errors.New("cannot close a channel")
	}
	return nil
}

func (m *poolServiceManager) Service(id service.ID) *service.Instance {
	defer callOnce(&m.afterLookup)
	for _, instance := range m.List(false) {
		if instance.ID == id {
			return instance
		}
	}
	return nil
}

func (m *poolServiceManager) List(includeAll bool) []*service.Instance {
	defer callOnce(&m.afterList)
	m.mu.Lock()
	defer m.mu.Unlock()
	list := slices.Clone(m.running)
	if includeAll {
		for _, serviceType := range services.Types() {
			list = append(list, &service.Instance{Type: serviceType})
		}
	}
	return list
}

func callOnce(hook *func()) {
	if call := *hook; call != nil {
		*hook = nil
		call()
	}
}

// slowPriceRepository lets other requests finish while a start waits for the price.
type slowPriceRepository struct {
	mockProposalRepository
	wait func() error
}

func (r *slowPriceRepository) EnrichProposalWithPrice(in market.ServiceProposal) (proposal.PricedServiceProposal, error) {
	if wait := r.wait; wait != nil {
		r.wait = nil
		if err := wait(); err != nil {
			return proposal.PricedServiceProposal{}, err
		}
	}
	return r.mockProposalRepository.EnrichProposalWithPrice(in)
}

// selectionAPI serves the services and the settings, which are saved to a file.
type selectionAPI struct {
	t       *testing.T
	engine  *gin.Engine
	manager *poolServiceManager
	prices  *slowPriceRepository
	path    string
	// duringSave is called once, to let another request go on while the selection is written.
	duringSave func()
}

func newSelectionAPI(t *testing.T, selected string) *selectionAPI {
	api := &selectionAPI{
		t:       t,
		engine:  summonTestGin(),
		manager: &poolServiceManager{},
		prices:  &slowPriceRepository{mockProposalRepository: mockProposalRepository{priceToAdd: market.Price{PricePerHour: big.NewInt(1), PricePerGiB: big.NewInt(1)}}},
		path:    filepath.Join(t.TempDir(), "config.toml"),
	}
	assert.NoError(t, os.WriteFile(api.path, []byte("active-services = '"+selected+"'"), 0600))
	previous := config.Current
	t.Cleanup(func() { config.Current = previous })
	config.Current = config.NewConfig()
	assert.NoError(t, config.Current.LoadUserConfig(api.path))
	// The command line has a list of its own, which must not be saved.
	config.Current.SetCLI(config.FlagActiveServices.Name, "openvpn")

	eventBus := eventbus.New()
	config.Current.EnableEventPublishing(eventBus)
	assert.NoError(t, eventBus.Subscribe(config.AppTopicConfig(config.FlagActiveServices.Name), func(interface{}) { callOnce(&api.duringSave) }))
	assert.NoError(t, AddRoutesForConfig(api.engine))
	assert.NoError(t, AddRoutesForService(api.manager, services.JSONParsersByType, api.prices, false)(api.engine))
	return api
}

func (api *selectionAPI) request(method, path, body string) int {
	resp := httptest.NewRecorder()
	api.engine.ServeHTTP(resp, httptest.NewRequest(method, path, strings.NewReader(body)))
	return resp.Code
}

// notSaved is how the node starts the selected services itself.
const notSaved = "?ignore_user_config=true"

func (api *selectionAPI) start(serviceType string, query ...string) int {
	return api.request(http.MethodPost, "/services"+strings.Join(query, ""), `{"provider_id":"node1","type":"`+serviceType+`"}`)
}

func (api *selectionAPI) stop(serviceType string, query ...string) int {
	for _, instance := range api.manager.List(false) {
		if instance.Type == serviceType {
			return api.request(http.MethodDelete, "/services/"+string(instance.ID)+strings.Join(query, ""), "")
		}
	}
	api.t.Errorf("%s is not running", serviceType)
	return 0
}

func (api *selectionAPI) saved() string {
	cfg := config.NewConfig()
	assert.NoError(api.t, cfg.LoadUserConfig(api.path))
	return cfg.GetString(config.FlagActiveServices.Name)
}

func Test_ServiceSelection_ChangesOnlyTheRequestedService(t *testing.T) {
	const typedByHand = "scraping, data_transfer, dvnp, dvpn, monitoring"
	api := newSelectionAPI(t, typedByHand)
	// Scraping is still starting, data_transfer has failed, and wireguard is not meant to be saved.
	for _, serviceType := range []string{"dvpn", "monitoring", "wireguard"} {
		assert.Equal(t, http.StatusCreated, api.start(serviceType, notSaved))
	}
	assert.Equal(t, http.StatusAccepted, api.stop("dvpn", notSaved))
	assert.Equal(t, http.StatusCreated, api.start("dvpn", notSaved))
	assert.Equal(t, typedByHand, api.saved())

	assert.Equal(t, http.StatusAccepted, api.stop("dvpn"))
	assert.Equal(t, "scraping,data_transfer,monitoring", api.saved(), "dvpn and the misspelled name should be gone")
	assert.Equal(t, http.StatusCreated, api.start("noop"))
	assert.Equal(t, "scraping,data_transfer,monitoring,noop", api.saved())

	// A start that is answered with an error is not saved, as the same error would end the node at its next startup.
	api.prices.wait = func() error { return errors.New("no price") }
	assert.Equal(t, http.StatusInternalServerError, api.start("openvpn"))
	assert.Equal(t, "scraping,data_transfer,monitoring,noop", api.saved())

	// It has exited before the start is saved, but it was selected already.
	api.prices.wait = func() error {
		assert.Equal(t, http.StatusAccepted, api.stop("data_transfer", notSaved))
		return nil
	}
	assert.Equal(t, http.StatusCreated, api.start("data_transfer"))
	assert.Equal(t, "scraping,data_transfer,monitoring,noop", api.saved())

	// The service is gone, although stopping it failed.
	api.manager.failStop = "noop"
	assert.Equal(t, http.StatusInternalServerError, api.stop("noop"))
	assert.Equal(t, "scraping,data_transfer,monitoring", api.saved())

	assert.Equal(t, http.StatusCreated, api.start("quic_scraping"))
	assert.Equal(t, "scraping,data_transfer,monitoring", api.saved())
	assert.Equal(t, http.StatusCreated, api.start("scraping"))
	assert.Equal(t, "scraping,data_transfer,monitoring", api.saved())
	assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
	assert.Equal(t, "data_transfer,monitoring", api.saved())
	assert.Len(t, api.manager.running, 3, "only monitoring, openvpn and wireguard should run, without the QUIC companion")

	// Scraping is also removed when it or its QUIC companion fails to stop.
	for _, serviceType := range []string{"scraping", "quic_scraping"} {
		api.manager.failStop = serviceType
		assert.Equal(t, http.StatusCreated, api.start("scraping"))
		assert.Equal(t, http.StatusInternalServerError, api.stop("scraping"), "%s could not be stopped", serviceType)
		assert.Equal(t, "data_transfer,monitoring", api.saved())
	}

	assert.NoError(t, os.Remove(api.path))
	assert.Equal(t, http.StatusInternalServerError, api.stop("monitoring"))
	assert.NoFileExists(t, api.path, "a refused stop must not save anything")

	assert.NoError(t, os.Mkdir(api.path, 0700))
	assert.Equal(t, http.StatusCreated, api.start("noop"), "a start must succeed although it cannot be saved")
}

func Test_ServiceSelection_StartsFromTheRunningServicesAfterAReset(t *testing.T) {
	api := newSelectionAPI(t, "data_transfer,noop")
	for _, serviceType := range []string{"dvpn", "monitoring", "scraping"} {
		assert.Equal(t, http.StatusCreated, api.start(serviceType, notSaved))
	}
	_, err := api.manager.Start(identity.FromAddress("node2"), "monitoring", nil, nil)
	assert.NoError(t, err)
	assert.Len(t, api.manager.running, 5, "scraping should have started its QUIC companion")

	assert.Equal(t, http.StatusOK, api.request(http.MethodPost, "/config/user", `{"data":{"active-services":null}}`))
	assert.Equal(t, http.StatusInternalServerError, api.stop("monitoring"))
	assert.Equal(t, http.StatusAccepted, api.stop("quic_scraping"))
	assert.NotContains(t, config.Current.GetUserConfig(), config.FlagActiveServices.Name)
	assert.Equal(t, http.StatusCreated, api.start("quic_scraping"))
	assert.Equal(t, http.StatusCreated, api.start("wireguard"))
	assert.ElementsMatch(t, []string{"dvpn", "monitoring", "scraping", "wireguard"}, strings.Split(api.saved(), ","))

	assert.Equal(t, http.StatusOK, api.request(http.MethodPost, "/config/user", `{"data":{"active-services":["dvpn"]}}`))
	assert.Equal(t, http.StatusAccepted, api.stop("dvpn"))
	assert.ElementsMatch(t, []string{"monitoring", "scraping", "wireguard"}, strings.Split(api.saved(), ","))

	// An empty list is not a missing one.
	assert.Equal(t, http.StatusOK, api.request(http.MethodPost, "/config/user", `{"data":{"active-services":""}}`))
	assert.Equal(t, http.StatusCreated, api.start("noop"))
	assert.Equal(t, "noop", api.saved())
}

func Test_ServiceSelection_QUICCompanionOnDesktop(t *testing.T) {
	api := newSelectionAPI(t, "quic_scraping,noop")
	assert.Equal(t, http.StatusCreated, api.start("scraping"))
	assert.Equal(t, "quic_scraping,noop,scraping", api.saved())
	assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
	assert.Equal(t, "noop", api.saved())

	assert.Equal(t, http.StatusOK, api.request(http.MethodPost, "/config/user", `{"data":{"active-services":"quic_scraping,noop"}}`))
	assert.Equal(t, http.StatusCreated, api.start("scraping", notSaved))
	assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
	assert.Equal(t, "noop", api.saved())

	// The start is answered with an error, so it is not saved.
	api.manager.failStart = "quic_scraping"
	assert.Equal(t, http.StatusInternalServerError, api.start("scraping"))
	assert.Equal(t, "noop", api.saved())
}

func Test_ServiceSelection_QUICCompanionOnAndroid(t *testing.T) {
	api := newSelectionAPI(t, "scraping,noop")
	api.engine = summonTestGin()
	assert.NoError(t, AddRoutesForConfig(api.engine))
	assert.NoError(t, AddRoutesForService(api.manager, services.JSONParsersByType, api.prices, true)(api.engine))

	// Scraping was selected already, but its companion was not.
	assert.Equal(t, http.StatusCreated, api.start("scraping"))
	assert.Equal(t, "noop,scraping,quic_scraping", api.saved())
	assert.Equal(t, http.StatusAccepted, api.stop("quic_scraping"))
	assert.Equal(t, "noop,scraping", api.saved())
	assert.Equal(t, http.StatusCreated, api.start("quic_scraping"))
	assert.Equal(t, "noop,scraping,quic_scraping", api.saved())
	assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
	assert.Equal(t, "noop", api.saved())

	// Scraping runs, although its companion could not be started.
	api.manager.failStart = "quic_scraping"
	assert.Equal(t, http.StatusInternalServerError, api.start("scraping", notSaved))
	assert.Equal(t, http.StatusAccepted, api.stop("scraping", notSaved))
	assert.Equal(t, "noop", api.saved())
	assert.Equal(t, http.StatusInternalServerError, api.start("scraping"))
	assert.Equal(t, "noop,scraping", api.saved())
	assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
	assert.Equal(t, "noop", api.saved())
	api.manager.failStart = ""

	assert.Equal(t, http.StatusOK, api.request(http.MethodPost, "/config/user", `{"data":{"active-services":null}}`))
	assert.Equal(t, http.StatusCreated, api.start("scraping"))
	assert.ElementsMatch(t, []string{"scraping", "quic_scraping"}, strings.Split(api.saved(), ","))
}

func Test_ServiceSelection_OverlappingRequests(t *testing.T) {
	t.Run("stopped before the start is saved", func(t *testing.T) {
		api := newSelectionAPI(t, "wireguard,monitoring")
		api.prices.wait = func() error {
			assert.Equal(t, http.StatusAccepted, api.stop("wireguard"))
			// Another instance runs now, but not the one that is about to be saved.
			assert.Equal(t, http.StatusCreated, api.start("wireguard", notSaved))
			return nil
		}
		assert.Equal(t, http.StatusCreated, api.start("wireguard"))
		assert.Equal(t, "monitoring", api.saved())
	})

	t.Run("started again before the stop is saved", func(t *testing.T) {
		api := newSelectionAPI(t, "wireguard,monitoring")
		assert.Equal(t, http.StatusCreated, api.start("wireguard", notSaved))
		api.manager.afterStop = func() { assert.Equal(t, http.StatusCreated, api.start("wireguard")) }
		assert.Equal(t, http.StatusAccepted, api.stop("wireguard"))
		assert.Equal(t, "wireguard,monitoring", api.saved())
	})

	t.Run("stopped while the start is being saved", func(t *testing.T) {
		api := newSelectionAPI(t, "monitoring")
		var stop sync.WaitGroup
		api.prices.wait = func() error {
			api.manager.afterLookup = func() {
				stop.Go(func() { assert.Equal(t, http.StatusAccepted, api.stop("wireguard")) })
				time.Sleep(50 * time.Millisecond) // The stop has to wait until the start is saved.
			}
			return nil
		}
		assert.Equal(t, http.StatusCreated, api.start("wireguard"))
		stop.Wait()
		assert.Equal(t, "monitoring", api.saved())
	})

	t.Run("started again while the stop is being saved", func(t *testing.T) {
		api := newSelectionAPI(t, "wireguard,monitoring")
		assert.Equal(t, http.StatusCreated, api.start("wireguard", notSaved))
		var start sync.WaitGroup
		api.manager.afterStop = func() {
			api.manager.afterList = func() {
				start.Go(func() { assert.Equal(t, http.StatusCreated, api.start("wireguard")) })
				time.Sleep(50 * time.Millisecond) // The start has to wait until the stop is saved.
			}
		}
		assert.Equal(t, http.StatusAccepted, api.stop("wireguard"))
		start.Wait()
		assert.Equal(t, "monitoring,wireguard", api.saved())
	})

	t.Run("scraping started again while its stop is being saved", func(t *testing.T) {
		api := newSelectionAPI(t, "scraping,monitoring")
		assert.Equal(t, http.StatusCreated, api.start("scraping", notSaved))
		var start sync.WaitGroup
		api.duringSave = func() {
			start.Go(func() { assert.Equal(t, http.StatusCreated, api.start("scraping")) })
			time.Sleep(50 * time.Millisecond) // Enough to start scraping and its QUIC companion.
		}
		assert.Equal(t, http.StatusAccepted, api.stop("scraping"))
		start.Wait()
		assert.Len(t, api.manager.running, 2, "the new QUIC companion should run as well")
		assert.Equal(t, "monitoring,scraping", api.saved())
	})

	t.Run("started at the same time", func(t *testing.T) {
		api := newSelectionAPI(t, "")
		serviceTypes := []string{"data_transfer", "dvpn", "monitoring", "noop", "openvpn", "scraping", "wireguard"}
		var requests sync.WaitGroup
		for _, serviceType := range serviceTypes {
			requests.Go(func() { assert.Equal(t, http.StatusCreated, api.start(serviceType)) })
		}
		requests.Wait()
		assert.ElementsMatch(t, serviceTypes, strings.Split(api.saved(), ","))
	})
}

func Test_ServiceStart_InvalidType(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/services",
		strings.NewReader(`{
			"type": "openvpn",
			"provider_id": "0x9edf75f870d87d2d1a69f0d950a99984ae955ee0",
			"options": {}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	apiErr := apierror.Parse(resp.Result())
	assert.Equal(t, "validation_failed", apiErr.Err.Code)
	assert.Contains(t, apiErr.Err.Fields, "type")
	assert.Equal(t, "invalid_value", apiErr.Err.Fields["type"].Code)
}

func Test_ServiceStart_InvalidOptions(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/services",
		strings.NewReader(`{
			"type": "errorprotocol",
			"provider_id": "0x9edf75f870d87d2d1a69f0d950a99984ae955ee0",
			"options": {}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	apiErr := apierror.Parse(resp.Result())
	assert.Equal(t, "validation_failed", apiErr.Err.Code)
	assert.Contains(t, apiErr.Err.Fields, "options")
	assert.Equal(t, "invalid_value", apiErr.Err.Fields["options"].Code)
}

func Test_ServiceStartAlreadyRunning(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/services",
		strings.NewReader(`{
			"type": "testprotocol",
			"provider_id": "0xproviderid",
			"options": {}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusUnprocessableEntity, resp.Code)
	assert.Equal(t, "err_service_running", apierror.Parse(resp.Result()).Err.Code)
}

func Test_ServiceStatus_NotFoundIsReturnedWhenNotStarted(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/services/1", nil)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusNotFound, resp.Code)
}

func Test_ServiceGetReturnsServiceInfo(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/services/6ba7b810-9dad-11d1-80b4-00c04fd430c8", nil)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(
		&mockServiceManager{},
		fakeOptionsParser,
		&mockProposalRepository{
			priceToAdd: market.Price{
				PricePerHour: big.NewInt(500_000_000_000_000_000),
				PricePerGiB:  big.NewInt(1_000_000_000_000_000_000),
			},
		},
		false,
	)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusOK, resp.Code)
	assert.JSONEq(
		t,
		`{
			"id":"6ba7b810-9dad-11d1-80b4-00c04fd430c8",
			"provider_id": "0xproviderid",
			"type": "testprotocol",
			"options": {"foo": "bar"},
			"status": "Running",
			"proposal": {
				"format": "service-proposal/v3",
				"compatibility": 3,
				"provider_id": "0xproviderid",
				"service_type": "testprotocol",
				"location": {
					"asn": 123,
					"country": "Lithuania",
					"city": "Vilnius"
				},
				"quality": {
				  "quality": 2.0,
				  "latency": 50,
				  "bandwidth": 10,
				  "uptime": 20
				},
				"price": {
                  "currency": "MYST",
                  "per_gib": 1000000000000000000,
                  "per_gib_tokens": {
                    "ether": "1",
                    "human": "1",
                    "wei": "1000000000000000000"
                  },
                  "per_hour": 500000000000000000,
                  "per_hour_tokens": {
                    "ether": "0.5",
                    "human": "0.5",
                    "wei": "500000000000000000"
                  }
                }
			}
		}`,
		resp.Body.String(),
	)
}
func Test_ServiceCreate_Returns400ErrorIfRequestBodyIsNotJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader("a"))
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Equal(t, "parse_failed", apierror.Parse(resp.Result()).Err.Code)
}

func Test_ServiceCreate_Returns422ErrorIfRequestBodyIsMissingFieldValues(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/services", strings.NewReader("{}"))
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	apiErr := apierror.Parse(resp.Result())
	assert.Equal(t, "validation_failed", apiErr.Err.Code)
	assert.Contains(t, apiErr.Err.Fields, "provider_id")
	assert.Equal(t, "required", apiErr.Err.Fields["provider_id"].Code)
	assert.Contains(t, apiErr.Err.Fields, "type")
	assert.Equal(t, "required", apiErr.Err.Fields["type"].Code)
}

func Test_ServiceStart_WithAccessPolicy(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/services?ignore_user_config=true",
		strings.NewReader(`{
			"type": "mockAccessPolicyService",
			"provider_id": "0x9edf75f870d87d2d1a69f0d950a99984ae955ee0",
			"access_policies": {
				"ids": ["verified-traffic", "dvpn-traffic", "12312312332132", "0x0000000000000001"]
			}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{
		priceToAdd: market.Price{
			PricePerHour: big.NewInt(500_000_000_000_000_000),
			PricePerGiB:  big.NewInt(1_000_000_000_000_000_000),
		},
	}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusCreated, resp.Code)
	assert.JSONEq(
		t,
		`{
			"id": "6ba7b810-9dad-11d1-80b4-00c04fd430c9",
			"provider_id": "0xproviderid",
			"type": "mockAccessPolicyService",
			"options": {"foo": "bar"},
			"status": "Running",
			"proposal": {
				"format": "service-proposal/v3",
				"compatibility": 3,
				"provider_id": "0xproviderid",
				"service_type": "mockAccessPolicyService",
				"location": {
					"asn": 123,
					"country": "Lithuania",
					"city": "Vilnius"
				},
				"quality": {
				  "quality": 2.0,
				  "latency": 50,
				  "bandwidth": 10,
				  "uptime": 20
				},
				"price": {
                  "currency": "MYST",
                  "per_gib": 1000000000000000000,
                  "per_gib_tokens": {
                    "ether": "1",
                    "human": "1",
                    "wei": "1000000000000000000"
                  },
                  "per_hour": 500000000000000000,
                  "per_hour_tokens": {
                    "ether": "0.5",
                    "human": "0.5",
                    "wei": "500000000000000000"
                  }
                },
				"access_policies": [
					{
						"id":"verified-traffic",
						"source": "https://some.domain/api/v1/lists/verified-traffic"
					},
					{
						"id":"0x0000000000000001",
						"source": "https://some.domain/api/v1/lists/0x0000000000000001"
					},
					{
						"id":"dvpn-traffic",
						"source": "https://some.domain/api/v1/lists/dvpn-traffic"
					},
					{
						"id":"12312312332132",
						"source": "https://some.domain/api/v1/lists/12312312332132"
					}
				]
			}
		}`,
		resp.Body.String(),
	)
}

func Test_ServiceStart_ReturnsBadRequest_WithUnknownParams(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"/services",
		strings.NewReader(`{
			"type": "mockAccessPolicyService",
			"provider_id": "0x9edf75f870d87d2d1a69f0d950a99984ae955ee0",
			"access_policy": {
				"ids": ["verified-traffic", "dvpn-traffic", "12312312332132", "0x0000000000000001"]
			}
		}`),
	)
	resp := httptest.NewRecorder()

	g := summonTestGin()
	err := AddRoutesForService(&mockServiceManager{}, fakeOptionsParser, &mockProposalRepository{}, false)(g)
	assert.NoError(t, err)

	g.ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Equal(t, "parse_failed", apierror.Parse(resp.Result()).Err.Code)
}
