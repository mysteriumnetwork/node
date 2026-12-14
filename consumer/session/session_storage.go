/*
 * Copyright (C) 2018 The "MysteriumNetwork/node" Authors.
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

package session

import (
	"errors"
	"math/big"
	"sync"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/rs/zerolog/log"

	"github.com/mysteriumnetwork/node/core/connection/connectionstate"
	"github.com/mysteriumnetwork/node/core/storage/boltdb"
	"github.com/mysteriumnetwork/node/eventbus"
	"github.com/mysteriumnetwork/node/identity"
	session_node "github.com/mysteriumnetwork/node/session"
	session_event "github.com/mysteriumnetwork/node/session/event"
	pingpong_event "github.com/mysteriumnetwork/node/session/pingpong/event"
)

const sessionStorageBucketName = "session-history"

type timeGetter func() time.Time

// Storage contains functions for storing, getting session objects.
type Storage struct {
	storage    *boltdb.Bolt
	timeGetter timeGetter

	mu             sync.RWMutex
	sessionsActive map[session_node.ID]History

	writeQueue chan func()
	stopQueue  chan struct{}
}

// NewSessionStorage creates session repository with given dependencies.
func NewSessionStorage(storage *boltdb.Bolt) *Storage {
	s := &Storage{
		storage:    storage,
		timeGetter: time.Now,

		sessionsActive: make(map[session_node.ID]History),
		writeQueue:     make(chan func(), 100),
		stopQueue:      make(chan struct{}),
	}
	go s.writeWorker()
	return s
}

func (repo *Storage) writeWorker() {
	for {
		select {
		case fn := <-repo.writeQueue:
			fn()
		case <-repo.stopQueue:
			return
		}
	}
}

// Close stops the background write worker.
func (repo *Storage) Close() {
	close(repo.stopQueue)
}

// Pruning limits: how many sessions one write transaction deletes, how long to
// pause between batches so other writers get the storage lock, and how long to
// wait after start before the first run.
var (
	pruneBatchSize      = 500
	pruneBatchPause     = 100 * time.Millisecond
	retentionStartDelay = time.Minute
)

// StartRetention deletes ended sessions older than retention shortly after
// start and then every interval, until Close. Without it the history grows
// forever, and a large history slows down every write to the node database.
// A zero or negative retention keeps the history forever.
func (repo *Storage) StartRetention(retention, interval time.Duration) {
	if retention <= 0 || interval <= 0 {
		return
	}

	go func() {
		timer := time.NewTimer(retentionStartDelay)
		defer timer.Stop()
		for {
			select {
			case <-repo.stopQueue:
				return
			case <-timer.C:
			}

			deleted, err := repo.Prune(retention)
			if err != nil {
				log.Error().Err(err).Msg("Failed to prune session history")
			} else if deleted > 0 {
				log.Info().Msgf("Pruned %d sessions older than %s from session history", deleted, retention)
			}
			timer.Reset(interval)
		}
	}()
}

// Prune deletes sessions whose last activity is older than retention, except
// sessions that are still active. It returns how many sessions it deleted.
func (repo *Storage) Prune(retention time.Duration) (int, error) {
	cutoff := repo.timeGetter().UTC().Add(-retention)
	total := 0
	for {
		deleted, err := repo.pruneBatch(cutoff)
		total += deleted
		if err != nil || deleted < pruneBatchSize {
			return total, err
		}

		select {
		case <-repo.stopQueue:
			return total, nil
		case <-time.After(pruneBatchPause):
		}
	}
}

func (repo *Storage) pruneBatch(cutoff time.Time) (int, error) {
	matcher := &expiredSession{cutoff: cutoff, active: repo.activeSessionIDs()}

	// Find runs in a bolt read transaction, which does not block writers, so it
	// does not take the storage lock: scanning a large history must not stall
	// session writes.
	var expired []History
	err := repo.storage.DB().
		From(sessionStorageBucketName).
		Select(matcher).
		Limit(pruneBatchSize).
		Find(&expired)
	if errors.Is(err, storm.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	repo.storage.Lock()
	defer repo.storage.Unlock()

	tx, err := repo.storage.DB().From(sessionStorageBucketName).Begin(true)
	if err != nil {
		return 0, err
	}
	for i := range expired {
		if err := tx.DeleteStruct(&expired[i]); err != nil && !errors.Is(err, storm.ErrNotFound) {
			_ = tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(expired), nil
}

func (repo *Storage) activeSessionIDs() map[session_node.ID]struct{} {
	repo.mu.RLock()
	defer repo.mu.RUnlock()

	ids := make(map[session_node.ID]struct{}, len(repo.sessionsActive))
	for id := range repo.sessionsActive {
		ids[id] = struct{}{}
	}
	return ids
}

// expiredSession matches stored sessions that are not active and whose last
// activity is before cutoff.
type expiredSession struct {
	cutoff time.Time
	active map[session_node.ID]struct{}
}

func (m *expiredSession) Match(i interface{}) (bool, error) {
	var session History
	switch v := i.(type) {
	case *History:
		session = *v
	case History:
		session = v
	default:
		return false, nil
	}

	if _, ok := m.active[session.SessionID]; ok {
		return false, nil
	}
	return lastActivity(session).Before(m.cutoff), nil
}

func lastActivity(session History) time.Time {
	if session.Updated.After(session.Started) {
		return session.Updated
	}
	return session.Started
}

// waitForQueue blocks until all queued writes have been processed.
func (repo *Storage) waitForQueue() {
	done := make(chan struct{})
	repo.writeQueue <- func() { close(done) }
	<-done
}

// Subscribe subscribes to relevant events of event bus.
func (repo *Storage) Subscribe(bus eventbus.Subscriber) error {
	if err := bus.Subscribe(session_event.AppTopicSession, repo.consumeServiceSessionEvent); err != nil {
		return err
	}
	if err := bus.SubscribeAsync(session_event.AppTopicDataTransferred, repo.consumeServiceSessionStatisticsEvent); err != nil {
		return err
	}
	if err := bus.SubscribeAsync(session_event.AppTopicTokensEarned, repo.consumeServiceSessionEarningsEvent); err != nil {
		return err
	}
	if err := bus.SubscribeAsync(connectionstate.AppTopicConnectionSession, repo.consumeConnectionSessionEvent); err != nil {
		return err
	}
	if err := bus.Subscribe(connectionstate.AppTopicConnectionStatistics, repo.consumeConnectionStatisticsEvent); err != nil {
		return err
	}
	return bus.SubscribeAsync(pingpong_event.AppTopicInvoicePaid, repo.consumeConnectionSpendingEvent)
}

// GetAll returns array of all sessions.
func (repo *Storage) GetAll() ([]History, error) {
	return repo.List(NewFilter())
}

// List retrieves stored entries.
func (repo *Storage) List(filter *Filter) (result []History, err error) {
	repo.storage.RLock()
	defer repo.storage.RUnlock()
	query := repo.storage.DB().
		From(sessionStorageBucketName).
		Select(filter.toMatcher()).
		OrderBy("Started").
		Reverse()

	err = query.Find(&result)
	if errors.Is(err, storm.ErrNotFound) {
		return []History{}, nil
	}

	return result, err
}

// Stats fetches aggregated statistics to Filter.Stats.
func (repo *Storage) Stats(filter *Filter) (result Stats, err error) {
	repo.storage.RLock()
	defer repo.storage.RUnlock()
	query := repo.storage.DB().
		From(sessionStorageBucketName).
		Select(filter.toMatcher()).
		OrderBy("Started").
		Reverse()

	result = NewStats()
	err = query.Each(new(History), func(record interface{}) error {
		session := record.(*History)

		result.Add(*session)

		return nil
	})
	return result, err
}

const stepDay = 24 * time.Hour

// StatsByDay retrieves aggregated statistics grouped by day to Filter.StatsByDay.
func (repo *Storage) StatsByDay(filter *Filter) (result map[time.Time]Stats, err error) {
	repo.storage.RLock()
	defer repo.storage.RUnlock()
	query := repo.storage.DB().
		From(sessionStorageBucketName).
		Select(filter.toMatcher()).
		OrderBy("Started").
		Reverse()

	// fill the period with zeros
	result = make(map[time.Time]Stats)
	if filter.StartedFrom != nil && filter.StartedTo != nil {
		for i := filter.StartedFrom.Truncate(stepDay); !i.After(*filter.StartedTo); i = i.Add(stepDay) {
			result[i] = NewStats()
		}
	}

	err = query.Each(new(History), func(record interface{}) error {
		session := record.(*History)

		i := session.Started.Truncate(stepDay)
		stats := result[i]
		stats.Add(*session)
		result[i] = stats

		return nil
	})
	return result, err
}

// consumeServiceSessionEvent consumes the provided sessions.
func (repo *Storage) consumeServiceSessionEvent(e session_event.AppEventSession) {
	sessionID := session_node.ID(e.Session.ID)

	switch e.Status {
	case session_event.RemovedStatus:
		repo.handleEndedEvent(sessionID)
	case session_event.CreatedStatus:
		repo.mu.Lock()
		repo.sessionsActive[sessionID] = History{
			SessionID:       sessionID,
			Direction:       DirectionProvided,
			ConsumerID:      e.Session.ConsumerID,
			HermesID:        e.Session.HermesID.Hex(),
			ProviderID:      identity.FromAddress(e.Session.Proposal.ProviderID),
			ServiceType:     e.Session.Proposal.ServiceType,
			ConsumerCountry: e.Session.ConsumerLocation.Country,
			ProviderCountry: e.Session.Proposal.Location.Country,
			Started:         e.Session.StartedAt.UTC(),
			Tokens:          new(big.Int),
		}
		repo.mu.Unlock()

		repo.handleCreatedEvent(sessionID)
	}
}

func (repo *Storage) consumeServiceSessionStatisticsEvent(e session_event.AppEventDataTransferred) {
	repo.mu.Lock()
	defer repo.mu.Unlock()

	sessionID := session_node.ID(e.ID)
	row, ok := repo.activeSession(sessionID)
	if !ok {
		return
	}

	row.DataSent = e.Down
	row.DataReceived = e.Up
	repo.sessionsActive[sessionID] = row
}

func (repo *Storage) consumeServiceSessionEarningsEvent(e session_event.AppEventTokensEarned) {
	repo.mu.Lock()
	defer repo.mu.Unlock()

	sessionID := session_node.ID(e.SessionID)
	row, ok := repo.activeSession(sessionID)
	if !ok {
		return
	}

	if big.NewInt(0).Cmp(e.Total) == 0 {
		log.Debug().Fields(map[string]interface{}{
			"sessionID":    sessionID,
			"consumerID":   row.ConsumerID,
			"providerID":   row.ProviderID,
			"dataReceived": row.DataReceived,
			"dataSent":     row.DataSent,
			"duration":     row.GetDuration(),
		}).Msgf("Zero earning event")
	}
	row.Tokens = e.Total
	repo.sessionsActive[sessionID] = row
}

func (repo *Storage) activeSession(sessionID session_node.ID) (History, bool) {
	history, ok := repo.sessionsActive[sessionID]
	if !ok {
		log.Warn().Msgf("Received a unknown session update, sessionID: %s", sessionID)
		return History{}, false
	}
	return history, true
}

// consumeConnectionSessionEvent consumes the session state change events
func (repo *Storage) consumeConnectionSessionEvent(e connectionstate.AppEventConnectionSession) {
	sessionID := e.SessionInfo.SessionID

	switch e.Status {
	case connectionstate.SessionEndedStatus:
		repo.handleEndedEvent(sessionID)
	case connectionstate.SessionCreatedStatus:
		repo.mu.Lock()
		repo.sessionsActive[sessionID] = History{
			SessionID:       sessionID,
			Direction:       DirectionConsumed,
			ConsumerID:      e.SessionInfo.ConsumerID,
			HermesID:        e.SessionInfo.HermesID.Hex(),
			ProviderID:      identity.FromAddress(e.SessionInfo.Proposal.ProviderID),
			ServiceType:     e.SessionInfo.Proposal.ServiceType,
			ConsumerCountry: e.SessionInfo.ConsumerLocation.Country,
			ProviderCountry: e.SessionInfo.Proposal.Location.Country,
			Started:         e.SessionInfo.StartedAt.UTC(),
			IPType:          e.SessionInfo.Proposal.Location.IPType,
			Tokens:          new(big.Int),
		}
		repo.mu.Unlock()

		repo.handleCreatedEvent(sessionID)
	}
}

func (repo *Storage) consumeConnectionStatisticsEvent(e connectionstate.AppEventConnectionStatistics) {
	repo.mu.Lock()
	defer repo.mu.Unlock()

	row, ok := repo.activeSession(e.SessionInfo.SessionID)
	if !ok {
		return
	}

	row.DataSent = e.Stats.BytesSent
	row.DataReceived = e.Stats.BytesReceived
	repo.sessionsActive[e.SessionInfo.SessionID] = row
}

func (repo *Storage) consumeConnectionSpendingEvent(e pingpong_event.AppEventInvoicePaid) {
	repo.mu.Lock()
	sessionID := session_node.ID(e.SessionID)

	row, ok := repo.activeSession(sessionID)
	if !ok {
		repo.mu.Unlock()
		return
	}
	row.Updated = repo.timeGetter().UTC()
	row.Tokens = e.Invoice.AgreementTotal
	repo.mu.Unlock()

	fn := func() {
		err := repo.storage.Update(sessionStorageBucketName, &row)
		if err != nil {
			log.Error().Err(err).Msgf("Session %v update failed", sessionID)
			return
		}

		repo.mu.Lock()
		repo.sessionsActive[sessionID] = row
		repo.mu.Unlock()
		log.Debug().Msgf("Session %v updated", sessionID)
	}
	select {
	case repo.writeQueue <- fn:
	case <-repo.stopQueue:
		log.Warn().Msgf("Session storage closed, dropping spending update for %v", sessionID)
	default:
		log.Warn().Msgf("Session write queue full, dropping spending update for %v", sessionID)
	}
}

func (repo *Storage) handleEndedEvent(sessionID session_node.ID) {
	repo.mu.Lock()

	row, ok := repo.sessionsActive[sessionID]
	if !ok {
		repo.mu.Unlock()
		log.Warn().Msgf("Can't find session %v to update", sessionID)
		return
	}

	row.Updated = repo.timeGetter().UTC()
	row.Status = StatusCompleted
	repo.mu.Unlock()

	fn := func() {
		err := repo.storage.Update(sessionStorageBucketName, &row)
		if err != nil {
			log.Error().Err(err).Msgf("Session %v update failed", sessionID)
			return
		}

		repo.mu.Lock()
		delete(repo.sessionsActive, sessionID)
		repo.mu.Unlock()
		log.Debug().Msgf("Session %v updated with final data", sessionID)
	}
	select {
	case repo.writeQueue <- fn:
	case <-repo.stopQueue:
		log.Warn().Msgf("Session storage closed, dropping end-event update for %v", sessionID)
	default:
		log.Warn().Msgf("Session write queue full, dropping end-event update for %v", sessionID)
	}
}

func (repo *Storage) handleCreatedEvent(sessionID session_node.ID) {
	repo.mu.Lock()

	row, ok := repo.sessionsActive[sessionID]
	if !ok {
		repo.mu.Unlock()
		log.Warn().Msgf("Can't find session %v to store", sessionID)
		return
	}

	row.Status = StatusNew
	repo.mu.Unlock()

	fn := func() {
		err := repo.storage.Store(sessionStorageBucketName, &row)
		if err != nil {
			log.Error().Err(err).Msgf("Session %v insert failed", row.SessionID)
			return
		}

		repo.mu.Lock()
		repo.sessionsActive[sessionID] = row
		repo.mu.Unlock()
		log.Debug().Msgf("Session %v saved", row.SessionID)
	}
	select {
	case repo.writeQueue <- fn:
	case <-repo.stopQueue:
		log.Warn().Msgf("Session storage closed, dropping create-event for %v", sessionID)
	default:
		log.Warn().Msgf("Session write queue full, dropping create-event for %v", sessionID)
	}
}
