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

package cli

import (
	"flag"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/urfave/cli/v2"

	"github.com/mysteriumnetwork/node/config"
	tequilapi_client "github.com/mysteriumnetwork/node/tequilapi/client"
)

func TestRun_FetchesProposalsOnlyWhenAsked(t *testing.T) {
	for _, tt := range []struct {
		command  string
		requests []string
	}{
		{command: "healthcheck", requests: []string{"/terms", "/healthcheck"}},
		{command: "proposals", requests: []string{"/terms", "/proposals"}},
	} {
		t.Run(tt.command, func(t *testing.T) {
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
			}))
			defer server.Close()

			addr := server.Listener.Addr().(*net.TCPAddr)
			app := &cliApp{tequilapi: tequilapi_client.NewClient(addr.IP.String(), addr.Port)}

			flags := flag.NewFlagSet("", flag.ContinueOnError)
			assert.NoError(t, config.FlagAgreedTermsConditions.Apply(flags))
			assert.NoError(t, flags.Parse([]string{"--" + config.FlagAgreedTermsConditions.Name, tt.command}))

			assert.NoError(t, app.Run(cli.NewContext(nil, flags, nil)))

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.requests, requests)
		})
	}
}
