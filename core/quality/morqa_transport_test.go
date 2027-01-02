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

package quality

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	"github.com/mysteriumnetwork/metrics"
	"github.com/mysteriumnetwork/node/core/beneficiary"
	"github.com/mysteriumnetwork/node/core/location/locationstate"
	"github.com/mysteriumnetwork/node/identity"
)

var (
	eventStartup = Event{
		EventName:   unlockEventName,
		Application: appInfo{Version: "test version"},
		Context:     "0x1234567890abcdef",
	}

	signerFactory = func(id identity.Identity) identity.Signer {
		return &identity.SignerFake{}
	}
)

func TestMORQATransport_SendEvent_HandlesSuccess(t *testing.T) {
	var events metrics.SignedBatch

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		_ = proto.Unmarshal(body, &events)
		response.WriteHeader(http.StatusAccepted)
	}))

	morqa := NewMorqaClient(httpClient, server.URL, signerFactory)

	go morqa.Start()
	defer morqa.Stop()

	transport := &morqaTransport{morqaClient: morqa, lp: &mockLocationResolver{}}

	err := transport.SendEvent(eventStartup)
	assert.NoError(t, err)

	assert.Eventually(t, func() bool {
		morqa.sendAll()
		if events.Batch == nil {
			return false
		}
		return len(events.Batch.Events) > 0
	}, 2*time.Second, 10*time.Millisecond)

	assert.Exactly(
		t,
		"c2lnbmVkChAiDgoMdGVzdCB2ZXJzaW9u",
		events.Signature,
	)

	assert.Exactly(
		t,
		&metrics.Event{
			IsProvider: false,
			TargetId:   "",
			Version: &metrics.VersionPayload{
				Version: "test version",
			},
		},
		events.Batch.Events[0],
	)
}

func TestMORQATransport_MapsBeneficiaryChange(t *testing.T) {
	mockTransport := buildMockEventsTransport(nil)
	sender := &Sender{Transport: mockTransport, AppVersion: "test version"}

	sender.sendBeneficiaryChanged(beneficiary.AppEventBeneficiaryChanged{
		Identity:    "0x1234567890abcdef",
		Stage:       beneficiary.ChangeStageSubmitted,
		Previous:    "0xaaa3333333333333333333333333333333333333",
		Beneficiary: "0x6666666666666666666666666666666666666666",
	})

	owner, event := mapEventToMetric(mockTransport.sentEvent)
	assert.Equal(t, "0x1234567890abcdef", owner)
	assert.Exactly(
		t,
		&metrics.Event{
			IsProvider: true,
			Metric: &metrics.Event_BeneficiaryChange{
				BeneficiaryChange: &metrics.BeneficiaryChangePayload{
					PreviousBeneficiary: "0xaaa3333333333333333333333333333333333333",
					Beneficiary:         "0x6666666666666666666666666666666666666666",
					Stage:               "submitted",
				},
			},
		},
		event,
	)
}

func TestMORQAT_sendMetrics_HandlesErrorsWithMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{
			"message": "invalid payload given"
		}`))
	}))

	morqa := NewMorqaClient(httpClient, server.URL, signerFactory)
	morqa.addMetric(metric{
		event: &metrics.Event{},
	})
	err := morqa.sendMetrics("")

	assert.EqualError(t, err, fmt.Sprintf(
		"server response invalid: 400 Bad Request (%s/batch). Possible error: invalid payload given",
		server.URL,
	))
}

func TestMORQATransport_SendEvent_HandlesValidationErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{
			"message": "validation problems",
			"errors": {
				"field": [ {"code": "required", "message": "Field is required"} ]
			}
		}`))
	}))

	morqa := NewMorqaClient(httpClient, server.URL, signerFactory)
	morqa.addMetric(metric{
		event: &metrics.Event{},
	})
	err := morqa.sendMetrics("")

	assert.EqualError(t, err, fmt.Sprintf(
		"server response invalid: 422 Unprocessable Entity (%s/batch). Possible error: validation problems",
		server.URL,
	))
}

func TestMORQA_ProposalQuality(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{
			"proposalId": { "providerId": "0x61400b27616f3ce15a86e4cd12c27c7a4d1c545c", "serviceType": "openvpn" },
			"quality": 2
		}, {
			"proposalId": { "providerId": "0xb724ba4f646babdebaaad1d1aea6b26df568e8f6", "serviceType": "openvpn" },
			"quality": 1
		}, {
			"proposalId": { "providerId": "0x093285d0a05ad5d9a05e0dae1eb69e7437fa02c6", "serviceType": "openvpn" },
			"quality": 0
		}]`))
	}))

	morqa := NewMorqaClient(httpClient, server.URL, signerFactory)
	proposalMetrics := morqa.ProposalsQuality()

	assert.Equal(t,
		[]ProposalQuality{
			{
				ProposalID: ProposalID{ProviderID: "0x61400b27616f3ce15a86e4cd12c27c7a4d1c545c", ServiceType: "openvpn"},
				Quality:    2,
			},
			{
				ProposalID: ProposalID{ProviderID: "0xb724ba4f646babdebaaad1d1aea6b26df568e8f6", ServiceType: "openvpn"},
				Quality:    1,
			},
			{
				ProposalID: ProposalID{ProviderID: "0x093285d0a05ad5d9a05e0dae1eb69e7437fa02c6", ServiceType: "openvpn"},
				Quality:    0,
			},
		},
		proposalMetrics,
	)
}

type mockLocationResolver struct{}

func (mlr *mockLocationResolver) GetOrigin() locationstate.Location {
	return locationstate.Location{}
}

func TestMORQA_ProviderQuality_HandlesErrorResponses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		body     string
		expected string
	}{
		{
			name:     "rate limit with a plain text body",
			status:   http.StatusTooManyRequests,
			body:     "Too many requests. Try again in 47.999980091s\n",
			expected: "server response invalid: 429 Too Many Requests (%s/provider/quality). Possible error: Too many requests. Try again in 47.999980091s",
		},
		{
			name:     "server error with a JSON message",
			status:   http.StatusInternalServerError,
			body:     `{"message": "internal error"}`,
			expected: "server response invalid: 500 Internal Server Error (%s/provider/quality). Possible error: internal error",
		},
		{
			name:     "server error with a long body",
			status:   http.StatusBadGateway,
			body:     strings.Repeat("a", 2*maxErrorMessageLength),
			expected: "server response invalid: 502 Bad Gateway (%s/provider/quality). Possible error: " + strings.Repeat("a", maxErrorMessageLength),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var requestCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			morqa := NewMorqaClient(httpClient, server.URL, signerFactory)

			// The second call is answered from the cache and has to report the same error.
			for i := 0; i < 2; i++ {
				_, err := morqa.ProviderQuality(identity.FromAddress(testProviderID))
				assert.EqualError(t, err, fmt.Sprintf(tt.expected, server.URL))
			}
			assert.EqualValues(t, 1, requestCount.Load())
		})
	}
}

func TestMORQA_MonitoringStatus_HandlesErrorResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"` + testProviderID + `": {"monitoring_status": "success"}}`))
	}))
	defer server.Close()

	morqa := NewMorqaClient(httpClient, server.URL, signerFactory)

	assert.Empty(t, morqa.MonitoringStatus([]string{testProviderID}))
}
