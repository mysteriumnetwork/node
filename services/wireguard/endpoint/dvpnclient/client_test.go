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

package dvpnclient

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

type recordedExec struct {
	calls [][]string
	fail  map[string]error
}

func (r *recordedExec) exec(args ...string) error {
	r.calls = append(r.calls, args)
	return r.fail[args[0]+" "+args[1]+" "+args[2]]
}

func newTestClient(existing map[string]bool, rec *recordedExec) *client {
	return &client{
		deviceExists: func(name string) bool { return existing[name] },
		sudoExec:     rec.exec,
	}
}

func TestUpCreatesMissingInterface(t *testing.T) {
	rec := &recordedExec{}
	c := newTestClient(nil, rec)

	err := c.up("myst20001")

	assert.NoError(t, err)
	assert.Equal(t, [][]string{
		{"ip", "link", "add", "dev", "myst20001", "type", "wireguard"},
		{"ip", "link", "set", "dev", "myst20001", "up"},
	}, rec.calls)
}

func TestUpReplacesLeftoverInterface(t *testing.T) {
	rec := &recordedExec{}
	c := newTestClient(map[string]bool{"myst20001": true}, rec)

	err := c.up("myst20001")

	assert.NoError(t, err)
	assert.Equal(t, [][]string{
		{"ip", "link", "del", "dev", "myst20001"},
		{"ip", "link", "add", "dev", "myst20001", "type", "wireguard"},
		{"ip", "link", "set", "dev", "myst20001", "up"},
	}, rec.calls)
}

func TestUpLeavesOtherInterfacesAlone(t *testing.T) {
	rec := &recordedExec{}
	c := newTestClient(map[string]bool{"myst20002": true}, rec)

	err := c.up("myst20001")

	assert.NoError(t, err)
	for _, call := range rec.calls {
		assert.NotContains(t, call, "myst20002")
	}
}

func TestUpFailsWhenLeftoverCannotBeRemoved(t *testing.T) {
	rec := &recordedExec{fail: map[string]error{"ip link del": errors.New("busy")}}
	c := newTestClient(map[string]bool{"myst20001": true}, rec)

	err := c.up("myst20001")

	assert.ErrorContains(t, err, "could not remove leftover interface myst20001")
	assert.Equal(t, [][]string{
		{"ip", "link", "del", "dev", "myst20001"},
	}, rec.calls)
}

func TestUpRemovesInterfaceWhenItCannotBeBroughtUp(t *testing.T) {
	rec := &recordedExec{fail: map[string]error{"ip link set": errors.New("no such device")}}
	c := newTestClient(nil, rec)

	err := c.up("myst20001")

	assert.Error(t, err)
	assert.Equal(t, [][]string{
		{"ip", "link", "add", "dev", "myst20001", "type", "wireguard"},
		{"ip", "link", "set", "dev", "myst20001", "up"},
		{"ip", "link", "del", "dev", "myst20001"},
	}, rec.calls)
}
