/*
 * Copyright (C) 2020 The "MysteriumNetwork/node" Authors.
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

package connection

import (
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/core/connection/connectionstate"
	"github.com/mysteriumnetwork/node/eventbus"
)

// connectionStatsInterval is the longest time between two statistics events on a
// connection's own topic. The connection's invoice payer checks every invoice
// against its connection's latest statistics, and providers measure the traffic
// every second, so these events must stay fresh whatever the report interval is.
const connectionStatsInterval = time.Second

type statsSupplier interface {
	Statistics() (connectionstate.Statistics, error)
}

type sessionSupplier interface {
	UUID() string
	Status() connectionstate.Status
}

// statsTracker reads a connection's statistics and publishes them. Every read goes
// to the connection's own topic (AppTopicConnectionStatisticsOf), at most
// connectionStatsInterval apart. The shared AppTopicConnectionStatistics, which the
// session history, quality reports, node state and the mobile statistics callback
// use, gets a read once per interval on average, so a node with many connections
// can report them less often.
type statsTracker struct {
	done        chan struct{}
	bus         eventbus.Publisher
	interval    time.Duration
	ownInterval time.Duration

	mu        sync.RWMutex
	lastStats connectionstate.Statistics
}

func newStatsTracker(bus eventbus.Publisher, interval time.Duration) statsTracker {
	ownInterval := connectionStatsInterval
	if interval > 0 && interval < ownInterval {
		ownInterval = interval
	}
	if interval <= 0 {
		// Report every read, as an interval of zero did before.
		interval = ownInterval
	}

	return statsTracker{
		done:        make(chan struct{}),
		bus:         bus,
		interval:    interval,
		ownInterval: ownInterval,
	}
}

func (s *statsTracker) start(session sessionSupplier, statsSupplier statsSupplier) {
	startedAt := time.Now()
	ticker := time.NewTicker(s.ownInterval)
	defer ticker.Stop()

	s.run(ticker.C, startedAt, session, statsSupplier)
}

func (s *statsTracker) run(ticks <-chan time.Time, startedAt time.Time, session sessionSupplier, statsSupplier statsSupplier) {
	// Shared reports follow the schedule startedAt + n*interval. A tick counts for a
	// report due up to half a tick later, so a tick that comes a few microseconds
	// early does not skip a report. After a late tick, reports that were missed are
	// dropped instead of sent together.
	nextReport := startedAt.Add(s.interval)
	slack := s.ownInterval / 2
	for {
		select {
		case tick := <-ticks:
			stats, err := statsSupplier.Statistics()
			if err != nil {
				log.Warn().Err(err).Msg("Could not get connection statistics")
				continue
			}

			event := connectionstate.AppEventConnectionStatistics{
				Stats:       stats,
				UUID:        session.UUID(),
				SessionInfo: session.Status(),
			}
			if reportUntil := tick.Add(slack); !reportUntil.Before(nextReport) {
				s.bus.Publish(connectionstate.AppTopicConnectionStatistics, event)
				for !nextReport.After(reportUntil) {
					nextReport = nextReport.Add(s.interval)
				}
			}
			s.bus.Publish(connectionstate.AppTopicConnectionStatisticsOf(event.UUID), event)

			s.mu.Lock()
			s.lastStats = stats
			s.mu.Unlock()

		case <-s.done:
			log.Info().Msg("Stopped publishing connection statistics")
			return
		}
	}
}

func (s *statsTracker) stats() connectionstate.Statistics {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.lastStats
}

func (s *statsTracker) stop() {
	s.done <- struct{}{}
}
