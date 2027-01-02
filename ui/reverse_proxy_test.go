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

package ui

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/auth"
)

type renewingAuth struct{}

const testCookieName = "token_test"

func (renewingAuth) CookieName() string { return testCookieName }

func (renewingAuth) ValidateToken(token string) (bool, error) {
	if token == "invalid" {
		return false, errors.New("invalid token")
	}
	return true, nil
}

func (renewingAuth) RenewToken(token string) (*auth.JWT, error) {
	if token == "fresh" {
		return nil, nil
	}
	return &auth.JWT{Token: "renewed", ExpirationTime: time.Now().Add(time.Hour), CookieName: testCookieName}, nil
}

func TestReverseProxy_RenewsBrowserSession(t *testing.T) {
	tequilapi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/logout" {
			http.SetCookie(w, &http.Cookie{Name: testCookieName, Value: "", Path: "/"})
		}
	}))
	defer tequilapi.Close()
	host, portStr, err := net.SplitHostPort(tequilapi.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.NoRoute(ReverseTequilapiProxy(host, port, renewingAuth{}))
	nodeUI := httptest.NewServer(router)
	defer nodeUI.Close()

	for _, test := range []struct {
		name, path, cookie, header string
		status                     int
		cookies                    []string
	}{
		{name: "old token in a cookie", path: "/tequilapi/identities", cookie: "old", status: 200, cookies: []string{"renewed"}},
		{name: "fresh token in a cookie", path: "/tequilapi/identities", cookie: "fresh", status: 200},
		{name: "old token in a header", path: "/tequilapi/identities", header: "Bearer old", status: 200},
		{name: "invalid token", path: "/tequilapi/identities", cookie: "invalid", status: 401},
		{name: "unprotected route", path: "/tequilapi/healthcheck", cookie: "old", status: 200},
		{name: "logout", path: "/tequilapi/auth/logout", cookie: "old", status: 200, cookies: []string{""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, nodeUI.URL+test.path, nil)
			require.NoError(t, err)
			if test.cookie != "" {
				req.AddCookie(&http.Cookie{Name: testCookieName, Value: test.cookie})
			}
			if test.header != "" {
				req.Header.Set("Authorization", test.header)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, test.status, resp.StatusCode)
			var cookies []string
			for _, c := range resp.Cookies() {
				cookies = append(cookies, c.Value)
			}
			assert.Equal(t, test.cookies, cookies)
		})
	}
}
