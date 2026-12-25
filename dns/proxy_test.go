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

package dns

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProxyFailedRunDoesNotAcquireReference(t *testing.T) {
	proxy := NewProxy("127.0.0.1", 65536, nil)
	require.Error(t, proxy.Run())
	// A second caller must attempt to bind, even before the first caller cleans up.
	require.Error(t, proxy.Run())
	require.Error(t, proxy.Stop())

	proxy.server.Addr = "127.0.0.1:0"
	require.NoError(t, proxy.Run())
	require.NoError(t, proxy.Run())
	require.NoError(t, proxy.Stop())
	require.NoError(t, proxy.Stop())
	require.Error(t, proxy.Stop())
}
