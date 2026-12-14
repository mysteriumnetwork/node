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
	"net"
	"net/url"
	"strconv"
	"time"
)

const (
	// KeepAlivePeriod is how often an idle peer pings. quic-go caps it at half of the
	// negotiated idle timeout, so with a peer that still uses a 10s idle timeout the
	// pings stay at 5s.
	KeepAlivePeriod = 15 * time.Second
	// MaxIdleTimeout closes a connection that received nothing for this long. Peers
	// agree on the lower of their two values.
	MaxIdleTimeout = 30 * time.Second
)

const (
	// ProtocolCommunication is the ALPN of the connection carrying the p2p channel.
	ProtocolCommunication = "myst-communication"
	// ProtocolTransport is the ALPN of the connection carrying the service traffic.
	ProtocolTransport = "myst-transport"
	// ProtocolSession is the ALPN of one connection carrying both the p2p channel and
	// the service traffic of a session, on a consumer port shared by all sessions.
	ProtocolSession = "myst-session"
)

const sessionURLScheme = "myst-session"

// SessionURL is the address a provider dials to join a session on the consumer's
// shared QUIC port. The token names the session on that port.
func SessionURL(host string, port int, token string) string {
	u := url.URL{
		Scheme: sessionURLScheme,
		User:   url.User(token),
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	return u.String()
}

// ParseSessionURL returns the address and session token of a URL made by SessionURL.
// It reports false for the plain host:port addresses of per-session consumer ports.
func ParseSessionURL(s string) (addr, token string, ok bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != sessionURLScheme || u.User == nil || u.Host == "" {
		return "", "", false
	}

	token = u.User.Username()
	if token == "" {
		return "", "", false
	}

	return u.Host, token, true
}
