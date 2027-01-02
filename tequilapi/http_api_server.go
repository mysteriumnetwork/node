/*
 * Copyright (C) 2017 The "MysteriumNetwork/node" Authors.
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

package tequilapi

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/mysteriumnetwork/go-rest/apierror"
	"github.com/mysteriumnetwork/node/tequilapi/middlewares"

	"github.com/mysteriumnetwork/node/core/node"

	"github.com/gin-gonic/gin"

	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

var corsConfig = cors.Config{
	MaxAge: 30 * 24 * time.Hour,
	AllowOriginFunc: func(_ string) bool {
		return false
	},
}

// APIServer interface represents control methods for underlying http api server
type APIServer interface {
	Wait() error
	StartServing()
	Stop()
	Address() (string, error)
}

// stopTimeout limits how long Stop waits for requests in progress. Event streams never
// finish on their own, so they always take the whole time.
const stopTimeout = time.Second

type apiServer struct {
	errorChannel chan error
	listener     net.Listener

	http *http.Server
}

type jwtAuthenticator interface {
	ValidateToken(token string) (bool, error)
	CookieName() string
}

// NewServer creates http api server for given address port and http handler
func NewServer(
	listener net.Listener,
	nodeOptions node.Options,
	authenticator jwtAuthenticator,
	handlers []func(e *gin.Engine) error,
) (APIServer, error) {
	gin.SetMode(modeFromOptions(nodeOptions))
	g := gin.New()
	g.Use(middlewares.ApplyCacheConfigMiddleware)
	g.Use(gin.Recovery())
	g.Use(cors.New(corsConfig))
	g.Use(middlewares.NewHostFilter())
	g.Use(apierror.ErrorHandler)

	if nodeOptions.TequilapiSecured {
		g.Use(middlewares.ApplyMiddlewareTokenAuth(authenticator))
	}

	// Set to protect localhost-only endpoints due to use of nodeUI proxy
	// With this set, context.ClientIP() will return only IP set by trusted proxy, not by a client!
	g.SetTrustedProxies([]string{"127.0.0.1"})

	for _, h := range handlers {
		err := h(g)
		if err != nil {
			return nil, err
		}
	}

	server := apiServer{
		errorChannel: make(chan error, 1),
		listener:     listener,

		http: &http.Server{Handler: g},
	}

	return &server, nil
}

func modeFromOptions(options node.Options) string {
	if options.FlagTequilapiDebugMode {
		return gin.DebugMode
	}

	return gin.ReleaseMode
}

// Stop method stops underlying http server. No request is answered after it returns,
// also not on connections that clients keep open.
func (server *apiServer) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if err := server.http.Shutdown(ctx); err != nil {
		log.Warn().Err(err).Msg("API requests still in progress, closing their connections")
		server.http.Close()
	}
	// The http server doesn't know the listener if it was never started.
	server.listener.Close()
}

// Wait method waits for http server to finish handling requests (i.e. when Stop() was called).
// It returns an error only if the server ended for another reason.
func (server *apiServer) Wait() error {
	return <-server.errorChannel
}

// Address method returns bind port for given http server (useful when random port is used)
func (server *apiServer) Address() (string, error) {
	return extractBoundAddress(server.listener)
}

// StartServing starts http request serving
func (server *apiServer) StartServing() {
	go server.serve()
	address, err := server.Address()
	if err != nil {
		log.Error().Err(err).Msg("Could not get tequila server address")
		return
	}
	log.Info().Msgf("API started on: %s", address)
}

func (server *apiServer) serve() {
	err := server.http.Serve(server.listener)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil // Stop was called.
	}
	server.errorChannel <- err
}

func extractBoundAddress(listener net.Listener) (string, error) {
	addr := listener.Addr()
	parts := strings.Split(addr.String(), ":")
	if len(parts) < 2 {
		return "", errors.New("Unable to locate address: " + addr.String())
	}
	return addr.String(), nil
}
