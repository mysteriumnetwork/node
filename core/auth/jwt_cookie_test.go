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

	"github.com/stretchr/testify/assert"
)

func TestCookieName_UniquePerKeyAndStable(t *testing.T) {
	// Example keys, test only.
	keyA := bytes.Repeat([]byte{0xA1}, 32)
	keyB := bytes.Repeat([]byte{0xB2}, 32)

	nameA := NewJWTAuthenticator(keyA).CookieName()
	nameB := NewJWTAuthenticator(keyB).CookieName()

	assert.NotEqual(t, nameA, nameB, "two nodes must not share a cookie name")
	assert.Equal(t, nameA, NewJWTAuthenticator(keyA).CookieName(), "name must be stable for the same key (survives restarts)")

	for _, name := range []string{nameA, nameB} {
		assert.True(t, strings.HasPrefix(name, JWTCookieNamePrefix))
		suffix := strings.TrimPrefix(name, JWTCookieNamePrefix)
		assert.Len(t, suffix, 8)
		_, err := hex.DecodeString(suffix)
		assert.NoError(t, err, "suffix must be plain hex, valid in a cookie name")
	}
	assert.NotContains(t, nameA, hex.EncodeToString(keyA)[:8], "name must not expose the key")
}
