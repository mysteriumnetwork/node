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

package endpoints

import (
	"bytes"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/core/auth"
	"github.com/mysteriumnetwork/node/tequilapi/middlewares"
)

// Example credentials, test only.
const (
	testUsername = "myst"
	testPassword = "example-password"
)

type fixedCredentials struct{}

func (fixedCredentials) CheckCredentials(username, password string) error {
	if username != testUsername || password != testPassword {
		return auth.ErrBadCredentials
	}
	return nil
}

func (fixedCredentials) ChangePassword(_, _, _ string) error { return nil }

// PasswordHash is part of the signing key; the example value is test only.
func (fixedCredentials) PasswordHash() (string, error) { return "example-hash", nil }

// newTestNode starts a minimal node API (auth routes + one protected route)
// signing its logins with the given key, as every node has its own key.
func newTestNode(t *testing.T, key []byte) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	jwtAuth := auth.NewJWTAuthenticator(key, fixedCredentials{})
	e := gin.New()
	e.Use(middlewares.ApplyMiddlewareTokenAuth(jwtAuth))
	require.NoError(t, AddRoutesForAuthentication(fixedCredentials{}, jwtAuth, nil)(e))
	e.GET("/protected", func(c *gin.Context) { c.Status(http.StatusOK) })

	s := httptest.NewServer(e)
	t.Cleanup(s.Close)
	return s
}

func login(t *testing.T, client *http.Client, node *httptest.Server) {
	t.Helper()
	body := []byte(`{"username":"` + testUsername + `","password":"` + testPassword + `"}`)
	resp, err := client.Post(node.URL+"/auth/login", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func logout(t *testing.T, client *http.Client, node *httptest.Server) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, node.URL+"/auth/logout", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

func protectedStatus(t *testing.T, client *http.Client, node *httptest.Server) int {
	t.Helper()
	resp, err := client.Get(node.URL + "/protected")
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

// Two nodes reached through the same host on different ports (e.g. Docker port
// mappings) share one cookie store in the browser: cookies are scoped per host,
// not per port. A login on one node must not end the login on the other.
func TestLoginCookie_TwoNodesOnOneHostKeepTheirOwnLogin(t *testing.T) {
	nodeA := newTestNode(t, bytes.Repeat([]byte{0xA1}, 32))
	nodeB := newTestNode(t, bytes.Repeat([]byte{0xB2}, 32))

	jar, err := cookiejar.New(nil) // like a browser: ignores the port
	require.NoError(t, err)
	client := &http.Client{Jar: jar}

	login(t, client, nodeA)
	login(t, client, nodeB)

	assert.Equal(t, http.StatusOK, protectedStatus(t, client, nodeA), "node A lost its login after logging in to node B")
	assert.Equal(t, http.StatusOK, protectedStatus(t, client, nodeB))
}

func TestLoginCookie_LogoutOnOneNodeKeepsTheOtherLoggedIn(t *testing.T) {
	nodeA := newTestNode(t, bytes.Repeat([]byte{0xA1}, 32))
	nodeB := newTestNode(t, bytes.Repeat([]byte{0xB2}, 32))

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar}

	login(t, client, nodeA)
	login(t, client, nodeB)
	logout(t, client, nodeB)

	assert.Equal(t, http.StatusOK, protectedStatus(t, client, nodeA), "logging out of node B ended the login on node A")
	assert.Equal(t, http.StatusUnauthorized, protectedStatus(t, client, nodeB), "node B is still logged in after logout")
}
