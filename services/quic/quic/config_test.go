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

package quic

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSessionURLRoundTrip(t *testing.T) {
	for _, host := range []string{"node.goproxies.com", "127.0.0.1", "::1"} {
		addr, token, ok := ParseSessionURL(SessionURL(host, 40123, "0123456789abcdef"))

		assert.True(t, ok, host)
		assert.Equal(t, "0123456789abcdef", token, host)
		assert.Contains(t, addr, "40123", host)
	}
}

func TestParseSessionURLRejectsOtherAddresses(t *testing.T) {
	for _, s := range []string{
		"node.goproxies.com:40123",
		"127.0.0.1:40123",
		"",
		"https://token@node.goproxies.com:40123",
		"myst-session://node.goproxies.com:40123",
		"myst-session://@node.goproxies.com:40123",
		"myst-session://token@",
	} {
		_, _, ok := ParseSessionURL(s)

		assert.False(t, ok, s)
	}
}
