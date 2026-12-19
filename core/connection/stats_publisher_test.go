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

package connection

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/mysteriumnetwork/node/core/connection/connectionstate"
	"github.com/mysteriumnetwork/node/mocks"
	"github.com/mysteriumnetwork/node/session"
)

const trackedConnection = "connection-1"

type stubSession struct{}

func (stubSession) UUID() string { return trackedConnection }

func (stubSession) Status() connectionstate.Status {
	return connectionstate.Status{SessionID: session.ID("session-1")}
}

// countingStats reports as many received bytes as it has been read, so an event shows which read it carries.
type countingStats struct {
	reads uint64
	err   error
}

func (cs *countingStats) Statistics() (connectionstate.Statistics, error) {
	if cs.err != nil {
		return connectionstate.Statistics{}, cs.err
	}
	cs.reads++
	return connectionstate.Statistics{BytesReceived: cs.reads}, nil
}

// runTicks runs the tracker over the given ticks and returns the received bytes of each event, by topic.
func runTicks(tracker *statsTracker, startedAt time.Time, ticks []time.Time, stats statsSupplier) (shared, own []uint64) {
	tickCh := make(chan time.Time)
	finished := make(chan struct{})
	go func() {
		tracker.run(tickCh, startedAt, stubSession{}, stats)
		close(finished)
	}()
	for _, tick := range ticks {
		tickCh <- tick
	}
	tracker.stop()
	<-finished

	return publishedReads(tracker.bus.(*mocks.EventBus))
}

// publishedReads returns the received bytes of each published event, by topic.
func publishedReads(bus *mocks.EventBus) (shared, own []uint64) {
	for _, entry := range bus.GetEventHistory() {
		event := entry.Event.(connectionstate.AppEventConnectionStatistics)
		switch entry.Topic {
		case connectionstate.AppTopicConnectionStatistics:
			shared = append(shared, event.Stats.BytesReceived)
		case connectionstate.AppTopicConnectionStatisticsOf(trackedConnection):
			own = append(own, event.Stats.BytesReceived)
		}
	}
	return shared, own
}

func ticksEvery(startedAt time.Time, step time.Duration, count int) []time.Time {
	ticks := make([]time.Time, count)
	for i := range ticks {
		ticks[i] = startedAt.Add(time.Duration(i+1) * step)
	}
	return ticks
}

func readsUpTo(count int) []uint64 {
	reads := make([]uint64, count)
	for i := range reads {
		reads[i] = uint64(i + 1)
	}
	return reads
}

func TestStatsTracker_ownTopicGetsEveryReadAndSharedTopicEveryInterval(t *testing.T) {
	startedAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	for name, test := range map[string]struct {
		interval        time.Duration
		wantInterval    time.Duration
		wantOwnInterval time.Duration
		ticks           int
		wantShared      []uint64
	}{
		"report interval above a second": {
			interval:        30 * time.Second,
			wantInterval:    30 * time.Second,
			wantOwnInterval: time.Second,
			ticks:           65,
			wantShared:      []uint64{30, 60},
		},
		"report interval of a second, the default": {
			interval:        time.Second,
			wantInterval:    time.Second,
			wantOwnInterval: time.Second,
			ticks:           5,
			wantShared:      readsUpTo(5),
		},
		"report interval below a second": {
			interval:        10 * time.Millisecond,
			wantInterval:    10 * time.Millisecond,
			wantOwnInterval: 10 * time.Millisecond,
			ticks:           5,
			wantShared:      readsUpTo(5),
		},
		"report interval not a whole number of seconds": {
			interval:        1500 * time.Millisecond,
			wantInterval:    1500 * time.Millisecond,
			wantOwnInterval: time.Second,
			ticks:           6,
			wantShared:      []uint64{1, 3, 4, 6},
		},
		"report interval not set": {
			interval:        0,
			wantInterval:    time.Second,
			wantOwnInterval: time.Second,
			ticks:           5,
			wantShared:      readsUpTo(5),
		},
		"negative report interval": {
			interval:        -time.Second,
			wantInterval:    time.Second,
			wantOwnInterval: time.Second,
			ticks:           5,
			wantShared:      readsUpTo(5),
		},
	} {
		t.Run(name, func(t *testing.T) {
			tracker := newStatsTracker(mocks.NewEventBus(), test.interval)
			assert.Equal(t, test.wantInterval, tracker.interval)
			assert.Equal(t, test.wantOwnInterval, tracker.ownInterval)

			stats := &countingStats{}
			shared, own := runTicks(&tracker, startedAt, ticksEvery(startedAt, tracker.ownInterval, test.ticks), stats)

			assert.Equal(t, readsUpTo(test.ticks), own, "every read must go to the connection's own topic")
			assert.Equal(t, test.wantShared, shared)
			assert.Equal(t, uint64(test.ticks), tracker.stats().BytesReceived, "stats() must return the latest read")
		})
	}
}

func TestStatsTracker_sharedTopicKeepsItsScheduleAfterALateTick(t *testing.T) {
	startedAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tracker := newStatsTracker(mocks.NewEventBus(), 30*time.Second)

	// A slow read made the ticker drop the ticks at 30s-34s, so the report due at 30s
	// goes out at 35s. The next one is still due at 60s, not 30s after the late one.
	ticks := []time.Time{
		startedAt.Add(29 * time.Second),
		startedAt.Add(35 * time.Second),
		startedAt.Add(59 * time.Second),
		startedAt.Add(60 * time.Second),
		startedAt.Add(61 * time.Second),
	}
	shared, own := runTicks(&tracker, startedAt, ticks, &countingStats{})

	assert.Equal(t, readsUpTo(5), own)
	assert.Equal(t, []uint64{2, 4}, shared)
}

func TestStatsTracker_sharedTopicIgnoresTickJitter(t *testing.T) {
	startedAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tracker := newStatsTracker(mocks.NewEventBus(), time.Second)

	// A ticker's values can be a few microseconds off its schedule, in both directions.
	ticks := []time.Time{
		startedAt.Add(time.Second + 2*time.Microsecond),
		startedAt.Add(2*time.Second + time.Microsecond),
		startedAt.Add(3*time.Second - 3*time.Microsecond),
	}
	shared, own := runTicks(&tracker, startedAt, ticks, &countingStats{})

	assert.Equal(t, readsUpTo(3), own)
	assert.Equal(t, readsUpTo(3), shared)
}

func TestStatsTracker_start(t *testing.T) {
	waitForReads := func(t *testing.T, bus *mocks.EventBus, reads int) {
		assert.Eventually(t, func() bool {
			_, own := publishedReads(bus)
			return len(own) >= reads
		}, 2*time.Second, time.Millisecond)
	}

	t.Run("reports every read when the interval is the tick", func(t *testing.T) {
		bus := mocks.NewEventBus()
		tracker := newStatsTracker(bus, 5*time.Millisecond)
		go tracker.start(stubSession{}, &countingStats{})
		waitForReads(t, bus, 20)
		tracker.stop()

		shared, own := publishedReads(bus)
		assert.Equal(t, own, shared, "a real ticker must not make the shared topic skip reads")
	})

	t.Run("reads every tick and reports at the interval", func(t *testing.T) {
		bus := mocks.NewEventBus()
		tracker := newStatsTracker(bus, time.Hour)
		tracker.ownInterval = 5 * time.Millisecond
		go tracker.start(stubSession{}, &countingStats{})
		waitForReads(t, bus, 5)
		tracker.stop()

		shared, _ := publishedReads(bus)
		assert.Empty(t, shared, "no report is due before the interval")
	})
}

func TestStatsTracker_failedReadPublishesNothing(t *testing.T) {
	startedAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tracker := newStatsTracker(mocks.NewEventBus(), time.Second)

	shared, own := runTicks(&tracker, startedAt, ticksEvery(startedAt, time.Second, 3), &countingStats{err: errors.New("no statistics")})

	assert.Empty(t, shared)
	assert.Empty(t, own)
	assert.Equal(t, connectionstate.Statistics{}, tracker.stats())
}
