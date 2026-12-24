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

package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
)

type passwordHashProvider interface {
	PasswordHash() (string, error)
}

// JWTAuthenticator contains JWT handling methods
type JWTAuthenticator struct {
	encryptionKey []byte
	passwords     passwordHashProvider
}

// JWT contains token details
type JWT struct {
	Token          string
	ExpirationTime time.Time
}

// Cookie returns the cookie which keeps the token in a browser.
func (token JWT) Cookie() *http.Cookie {
	return &http.Cookie{
		Name:     JWTCookieName,
		Value:    token.Token,
		Expires:  token.ExpirationTime,
		HttpOnly: true,
		Secure:   false,
		Path:     "/",
	}
}

// JWTEncryptionKey contains the encryption key for JWT
type JWTEncryptionKey []byte

// JWTCookieName name of the cookie JWT token is stored in
const JWTCookieName string = "token"

type jwtClaims struct {
	Username string           `json:"username"`
	LoginAt  *jwt.NumericDate `json:"login_at,omitempty"`
	jwt.RegisteredClaims
}

const (
	// expiresIn is how long a token is valid without being renewed.
	expiresIn = time.Hour
	// maxSessionAge is how long after the login its token can be renewed.
	maxSessionAge = 6 * time.Hour
	// renewAfter avoids a new token on every request.
	renewAfter = 5 * time.Minute
)

// NewJWTAuthenticator creates a new JWT authentication instance
func NewJWTAuthenticator(encryptionKey JWTEncryptionKey, passwords passwordHashProvider) *JWTAuthenticator {
	return &JWTAuthenticator{
		encryptionKey: encryptionKey,
		passwords:     passwords,
	}
}

// CreateToken creates a new JWT token
func (jwtAuth *JWTAuthenticator) CreateToken(username string) (JWT, error) {
	key, err := jwtAuth.signingKey()
	if err != nil {
		return JWT{}, err
	}

	now := time.Now()
	return signToken(key, username, now, sessionExpiration(now, now))
}

// ValidateToken validates a JWT token
func (jwtAuth *JWTAuthenticator) ValidateToken(token string) (bool, error) {
	key, err := jwtAuth.signingKey()
	if err != nil {
		return false, err
	}

	if _, err := parseToken(key, token); err != nil {
		return false, err
	}

	return true, nil
}

// RenewToken returns a token with a later expiration for the same login, or nil if it is too early to renew it
// or the login has reached its maximum age.
func (jwtAuth *JWTAuthenticator) RenewToken(token string) (*JWT, error) {
	// The new token has to be signed with the key which validated the old one: the password may change in between.
	key, err := jwtAuth.signingKey()
	if err != nil {
		return nil, err
	}

	claims, err := parseToken(key, token)
	if err != nil {
		return nil, err
	}
	if claims.LoginAt == nil || claims.ExpiresAt == nil {
		return nil, nil
	}

	expirationTime := sessionExpiration(claims.LoginAt.Time, time.Now())
	if expirationTime.Sub(claims.ExpiresAt.Time) < renewAfter {
		return nil, nil
	}

	renewed, err := signToken(key, claims.Username, claims.LoginAt.Time, expirationTime)
	if err != nil {
		return nil, err
	}

	return &renewed, nil
}

func signToken(key []byte, username string, loginAt, expirationTime time.Time) (JWT, error) {
	claims := &jwtClaims{
		Username: username,
		LoginAt:  jwt.NewNumericDate(loginAt),
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expirationTime),
		},
	}

	tokenString, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		return JWT{}, err
	}

	return JWT{Token: tokenString, ExpirationTime: expirationTime}, nil
}

func parseToken(key []byte, token string) (*jwtClaims, error) {
	claims := &jwtClaims{}

	tkn, err := jwt.ParseWithClaims(token, claims, func(token *jwt.Token) (interface{}, error) {
		return key, nil
	})
	if err != nil {
		return nil, err
	}

	if tkn == nil || !tkn.Valid {
		return nil, errors.New("invalid JWT token")
	}

	return claims, nil
}

func sessionExpiration(loginAt, now time.Time) time.Time {
	expirationTime, limit := now.Add(expiresIn), loginAt.Add(maxSessionAge)
	if limit.Before(expirationTime) {
		return limit
	}

	return expirationTime
}

// signingKey depends on the current password, so changing the password invalidates all tokens issued before.
func (jwtAuth *JWTAuthenticator) signingKey() ([]byte, error) {
	passwordHash, err := jwtAuth.passwords.PasswordHash()
	if err != nil {
		return nil, errors.Wrap(err, "could not get password hash")
	}

	mac := hmac.New(sha256.New, jwtAuth.encryptionKey)
	mac.Write([]byte(passwordHash))

	return mac.Sum(nil), nil
}
