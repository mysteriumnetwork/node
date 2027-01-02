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

package auth

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCookieName_UniquePerKeyAndStable(t *testing.T) {
	// Example keys, test only.
	keyA := bytes.Repeat([]byte{0xA1}, 32)
	keyB := bytes.Repeat([]byte{0xB2}, 32)

	nameA := NewJWTAuthenticator(keyA, nil).CookieName()
	nameB := NewJWTAuthenticator(keyB, nil).CookieName()

	assert.NotEqual(t, nameA, nameB, "two nodes must not share a cookie name")
	assert.Equal(t, nameA, NewJWTAuthenticator(keyA, nil).CookieName(), "name must be stable for the same key (survives restarts)")

	for _, name := range []string{nameA, nameB} {
		assert.True(t, strings.HasPrefix(name, JWTCookieNamePrefix))
		suffix := strings.TrimPrefix(name, JWTCookieNamePrefix)
		assert.Len(t, suffix, 8)
		_, err := hex.DecodeString(suffix)
		assert.NoError(t, err, "suffix must be plain hex, valid in a cookie name")
	}
	assert.NotContains(t, nameA, hex.EncodeToString(keyA)[:8], "name must not expose the key")
}

// The signing key depends on the password, the cookie name does not: after a password change the
// browser keeps using the same cookie, and every new token is stored under that name.
func TestCookieName_StaysTheSameWhenThePasswordChanges(t *testing.T) {
	authenticator, jwtAuth := newTestAuth(t, t.TempDir())
	require.NoError(t, authenticator.manager.SetPassword("example-old-password"))
	name := jwtAuth.CookieName()

	token := issueToken(t, jwtAuth)
	assert.Equal(t, name, token.CookieName)
	assert.Equal(t, name, token.Cookie().Name)

	require.NoError(t, authenticator.ChangePassword(testUser, "example-old-password", "example-new-password"))

	assert.Equal(t, name, jwtAuth.CookieName())
	assert.Equal(t, name, issueToken(t, jwtAuth).Cookie().Name)
}

// A renewed token keeps the node's cookie name, otherwise the browser would store it under another
// name and the login would end when the old cookie expires.
func TestCookieName_KeptOnRenewal(t *testing.T) {
	_, jwtAuth := newTestAuth(t, t.TempDir())
	key, err := jwtAuth.signingKey()
	require.NoError(t, err)

	now := time.Now()
	token, err := signToken(key, testUser, now.Add(-3*time.Hour), now.Add(time.Minute))
	require.NoError(t, err)

	renewed, err := jwtAuth.RenewToken(token.Token)
	require.NoError(t, err)
	require.NotNil(t, renewed)
	assert.Equal(t, jwtAuth.CookieName(), renewed.CookieName)
	assert.Equal(t, jwtAuth.CookieName(), renewed.Cookie().Name)
}
