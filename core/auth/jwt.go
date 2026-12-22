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
	"encoding/hex"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
)

// JWTAuthenticator contains JWT handling methods
type JWTAuthenticator struct {
	encryptionKey []byte
	cookieName    string
}

// JWT contains token details
type JWT struct {
	Token          string
	ExpirationTime time.Time
}

// JWTEncryptionKey contains the encryption key for JWT
type JWTEncryptionKey []byte

// JWTCookieNamePrefix is the start of the name of the cookie the JWT token is stored in.
// The full name is unique per node, see CookieName.
const JWTCookieNamePrefix string = "token_"

// cookieNameLabel separates the cookie-name derivation from any other use of the key.
const cookieNameLabel = "tequilapi cookie name"

type jwtClaims struct {
	Username string `json:"username"`
	jwt.RegisteredClaims
}

const expiresIn = 48 * time.Hour

// NewJWTAuthenticator creates a new JWT authentication instance
func NewJWTAuthenticator(encryptionKey JWTEncryptionKey) *JWTAuthenticator {
	auth := &JWTAuthenticator{
		encryptionKey: encryptionKey,
		cookieName:    cookieNameForKey(encryptionKey),
	}

	return auth
}

// CreateToken creates a new JWT token
func (jwtAuth *JWTAuthenticator) CreateToken(username string) (JWT, error) {
	expirationTime := jwtAuth.getExpirationTime()
	claims := &jwtClaims{
		Username: username,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expirationTime),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(jwtAuth.encryptionKey)
	if err != nil {
		return JWT{}, err
	}

	return JWT{Token: tokenString, ExpirationTime: expirationTime}, nil
}

// ValidateToken validates a JWT token
func (jwtAuth *JWTAuthenticator) ValidateToken(token string) (bool, error) {
	claims := &jwtClaims{}

	tkn, err := jwt.ParseWithClaims(token, claims, func(token *jwt.Token) (interface{}, error) {
		return jwtAuth.encryptionKey, nil
	})
	if err != nil {
		return false, err
	}

	if tkn == nil || !tkn.Valid {
		return false, errors.New("invalid JWT token")
	}

	return true, nil
}

// CookieName returns the name of the cookie this node keeps its login token in.
//
// Browsers scope cookies per host, not per port. Two nodes opened through the same
// host (e.g. Docker port mappings 4449 and 4450 on one machine) would otherwise
// overwrite each other's login cookie. The name is derived from the node's own JWT
// key, so it is unique per node and stable across restarts, and reveals nothing
// about the key.
func (jwtAuth *JWTAuthenticator) CookieName() string {
	return jwtAuth.cookieName
}

func cookieNameForKey(key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(cookieNameLabel))
	return JWTCookieNamePrefix + hex.EncodeToString(mac.Sum(nil)[:4])
}

func (jwtAuth *JWTAuthenticator) getExpirationTime() time.Time {
	return time.Now().Add(expiresIn)
}
