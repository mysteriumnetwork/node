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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mysteriumnetwork/node/config"
	"github.com/mysteriumnetwork/node/core/auth"
	"github.com/mysteriumnetwork/node/tequilapi/contract"
	"github.com/mysteriumnetwork/node/tequilapi/middlewares"
)

func TestChangePassword_ReplacesTokens(t *testing.T) {
	config.Current.SetDefault(config.FlagDataDir.Name, t.TempDir())
	authenticator := auth.NewAuthenticator()
	jwtAuth := auth.NewJWTAuthenticator(auth.JWTEncryptionKey("key"), authenticator)

	router := summonTestGin()
	router.Use(middlewares.ApplyMiddlewareTokenAuth(jwtAuth))
	require.NoError(t, AddRoutesForAuthentication(authenticator, jwtAuth, nil)(router))
	router.GET("/protected", func(c *gin.Context) { c.Status(http.StatusOK) })

	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.AddCookie(&http.Cookie{Name: jwtAuth.CookieName(), Value: token})
		}
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}
	tokenFrom := func(resp *httptest.ResponseRecorder) string {
		require.Equal(t, http.StatusOK, resp.Code)
		var res contract.AuthResponse
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&res))
		cookies := resp.Result().Cookies()
		require.Len(t, cookies, 1)
		assert.Equal(t, res.Token, cookies[0].Value)
		return res.Token
	}

	user, password := config.FlagTequilapiUsername.Value, config.FlagTequilapiPassword.Value
	oldToken := tokenFrom(call(http.MethodPost, "/auth/login", "", `{"username":"`+user+`","password":"`+password+`"}`))

	resp := call(http.MethodPut, "/auth/password", oldToken, `{"username":"`+user+`","old_password":"wrong","new_password":"new"}`)
	assert.Equal(t, http.StatusUnauthorized, resp.Code)
	assert.Empty(t, resp.Result().Cookies())
	assert.Equal(t, http.StatusOK, call(http.MethodGet, "/protected", oldToken, "").Code)

	newToken := tokenFrom(call(http.MethodPut, "/auth/password", oldToken, `{"username":"`+user+`","old_password":"`+password+`","new_password":"new"}`))
	assert.Equal(t, http.StatusUnauthorized, call(http.MethodGet, "/protected", oldToken, "").Code)
	assert.Equal(t, http.StatusOK, call(http.MethodGet, "/protected", newToken, "").Code)
}
