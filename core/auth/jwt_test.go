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
