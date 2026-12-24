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
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testUser = "myst"

var testKey = JWTEncryptionKey("test-encryption-key")

func newTestAuth(t *testing.T, dir string) (*Authenticator, *JWTAuthenticator) {
	t.Helper()
	authenticator := &Authenticator{manager: NewCredentialsManager(dir)}
	return authenticator, NewJWTAuthenticator(testKey, authenticator)
}

func issueToken(t *testing.T, jwtAuth *JWTAuthenticator) JWT {
	t.Helper()
	token, err := jwtAuth.CreateToken(testUser)
	require.NoError(t, err)
	return token
}

func assertValid(t *testing.T, jwtAuth *JWTAuthenticator, token JWT) {
	t.Helper()
	valid, err := jwtAuth.ValidateToken(token.Token)
	assert.NoError(t, err)
	assert.True(t, valid)
}

func assertInvalid(t *testing.T, jwtAuth *JWTAuthenticator, token JWT) {
	t.Helper()
	valid, err := jwtAuth.ValidateToken(token.Token)
	assert.Error(t, err)
	assert.False(t, valid)
}

func TestJWT_ExpiresInOneHour(t *testing.T) {
	_, jwtAuth := newTestAuth(t, t.TempDir())

	token := issueToken(t, jwtAuth)

	assertValid(t, jwtAuth, token)
	assert.WithinDuration(t, time.Now().Add(time.Hour), token.ExpirationTime, 5*time.Second)
}

func TestJWT_SurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	authenticator, jwtAuth := newTestAuth(t, dir)
	require.NoError(t, authenticator.manager.SetPassword("password"))
	token := issueToken(t, jwtAuth)

	_, restarted := newTestAuth(t, dir)

	assertValid(t, restarted, token)
}

func TestJWT_PasswordChangeInvalidatesTokens(t *testing.T) {
	authenticator, jwtAuth := newTestAuth(t, t.TempDir())
	require.NoError(t, authenticator.manager.SetPassword("old"))
	token := issueToken(t, jwtAuth)

	require.ErrorIs(t, authenticator.ChangePassword(testUser, "wrong", "new"), ErrUnauthorized)
	assertValid(t, jwtAuth, token)

	require.NoError(t, authenticator.ChangePassword(testUser, "old", "new"))
	assertInvalid(t, jwtAuth, token)
	assertValid(t, jwtAuth, issueToken(t, jwtAuth))
}

func TestJWT_PasswordResetByAnotherProcessInvalidatesTokens(t *testing.T) {
	dir := t.TempDir()
	authenticator, jwtAuth := newTestAuth(t, dir)
	require.NoError(t, authenticator.manager.SetPassword("password"))
	token := issueToken(t, jwtAuth)

	// The reset command writes the password file while the node is running.
	require.NoError(t, NewCredentialsManager(dir).SetPassword("password"))

	assertInvalid(t, jwtAuth, token)
}

func TestJWT_TokensOfOlderVersionsAreInvalid(t *testing.T) {
	authenticator, jwtAuth := newTestAuth(t, t.TempDir())
	require.NoError(t, authenticator.manager.SetPassword("password"))

	// Older versions signed tokens with the stored key itself.
	old, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &jwtClaims{
		Username:         testUser,
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(48 * time.Hour))},
	}).SignedString([]byte(testKey))
	require.NoError(t, err)

	assertInvalid(t, jwtAuth, JWT{Token: old})
}

func TestJWT_Renew(t *testing.T) {
	_, jwtAuth := newTestAuth(t, t.TempDir())
	key, err := jwtAuth.signingKey()
	require.NoError(t, err)

	for _, test := range []struct {
		name           string
		loginAgo       time.Duration
		expiresIn      time.Duration
		renewedExpires time.Duration // 0 if the token must not be renewed
	}{
		{name: "just issued", loginAgo: 0, expiresIn: time.Hour},
		{name: "used within 5 minutes", loginAgo: 4 * time.Minute, expiresIn: 56 * time.Minute},
		{name: "used later", loginAgo: 10 * time.Minute, expiresIn: 50 * time.Minute, renewedExpires: time.Hour},
		{name: "about to expire", loginAgo: 3 * time.Hour, expiresIn: time.Minute, renewedExpires: time.Hour},
		{name: "close to the limit", loginAgo: 5*time.Hour + 30*time.Minute, expiresIn: 10 * time.Minute, renewedExpires: 30 * time.Minute},
		{name: "reached the limit", loginAgo: 5*time.Hour + 30*time.Minute, expiresIn: 30 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			loginAt := now.Add(-test.loginAgo)
			token, err := signToken(key, testUser, loginAt, now.Add(test.expiresIn))
			require.NoError(t, err)

			renewed, err := jwtAuth.RenewToken(token.Token)
			require.NoError(t, err)

			if test.renewedExpires == 0 {
				assert.Nil(t, renewed)
				return
			}
			require.NotNil(t, renewed)
			assertValid(t, jwtAuth, *renewed)
			assert.WithinDuration(t, now.Add(test.renewedExpires), renewed.ExpirationTime, 2*time.Second)

			claims, err := parseToken(key, renewed.Token)
			require.NoError(t, err)
			assert.Equal(t, testUser, claims.Username)
			assert.Equal(t, loginAt.Unix(), claims.LoginAt.Unix(), "renewing must not move the login time")
		})
	}
}

func TestJWT_RenewRefusesInvalidTokens(t *testing.T) {
	authenticator, jwtAuth := newTestAuth(t, t.TempDir())
	require.NoError(t, authenticator.manager.SetPassword("old"))
	key, err := jwtAuth.signingKey()
	require.NoError(t, err)

	expired, err := signToken(key, testUser, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Minute))
	require.NoError(t, err)
	renewed, err := jwtAuth.RenewToken(expired.Token)
	assert.Error(t, err)
	assert.Nil(t, renewed)

	token, err := signToken(key, testUser, time.Now().Add(-time.Hour), time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, authenticator.ChangePassword(testUser, "old", "new"))
	renewed, err = jwtAuth.RenewToken(token.Token)
	assert.Error(t, err)
	assert.Nil(t, renewed)
}
