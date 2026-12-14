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

package session

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	session_node "github.com/mysteriumnetwork/node/session"
)

var retentionNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func historyAt(id string, started, updated time.Time) History {
	return History{
		SessionID: session_node.ID(id),
		Direction: DirectionConsumed,
		Status:    StatusCompleted,
		Started:   started,
		Updated:   updated,
	}
}

func storedIDs(t *testing.T, storage *Storage) []string {
	t.Helper()
	all, err := storage.GetAll()
	require.NoError(t, err)
	ids := make([]string, 0, len(all))
	for _, h := range all {
		ids = append(ids, string(h.SessionID))
	}
	sort.Strings(ids)
	return ids
}

func TestSessionStorage_PruneDeletesOnlyExpiredEndedSessions(t *testing.T) {
	day := 24 * time.Hour
	storage, cleanup := newStorageWithSessions(
		historyAt("expired", retentionNow.Add(-100*day), retentionNow.Add(-100*day+time.Hour)),
		historyAt("never-updated-expired", retentionNow.Add(-100*day), time.Time{}),
		historyAt("recent", retentionNow.Add(-day), retentionNow.Add(-day+time.Hour)),
		historyAt("long-but-recently-updated", retentionNow.Add(-100*day), retentionNow.Add(-time.Hour)),
		historyAt("active-old", retentionNow.Add(-100*day), time.Time{}),
	)
	defer cleanup()
	storage.timeGetter = func() time.Time { return retentionNow }
	storage.sessionsActive["active-old"] = History{SessionID: "active-old"}

	deleted, err := storage.Prune(90 * day)

	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Equal(t, []string{"active-old", "long-but-recently-updated", "recent"}, storedIDs(t, storage))
}

func TestSessionStorage_PruneDeletesInBatches(t *testing.T) {
	defer func(size int, pause time.Duration) { pruneBatchSize, pruneBatchPause = size, pause }(pruneBatchSize, pruneBatchPause)
	pruneBatchSize, pruneBatchPause = 2, 0

	var sessions []History
	for i := 0; i < 5; i++ {
		sessions = append(sessions, historyAt(fmt.Sprintf("old-%d", i), retentionNow.Add(-48*time.Hour), time.Time{}))
	}
	sessions = append(sessions, historyAt("new", retentionNow.Add(-time.Minute), time.Time{}))
	storage, cleanup := newStorageWithSessions(sessions...)
	defer cleanup()
	storage.timeGetter = func() time.Time { return retentionNow }

	deleted, err := storage.Prune(24 * time.Hour)

	require.NoError(t, err)
	assert.Equal(t, 5, deleted)
	assert.Equal(t, []string{"new"}, storedIDs(t, storage))
}

func TestSessionStorage_PruneEmptyHistory(t *testing.T) {
	storage, cleanup := newStorage()
	defer cleanup()

	deleted, err := storage.Prune(time.Hour)

	require.NoError(t, err)
	assert.Zero(t, deleted)
}

func TestSessionStorage_StartRetentionPrunesInBackground(t *testing.T) {
	defer func(delay time.Duration) { retentionStartDelay = delay }(retentionStartDelay)
	retentionStartDelay = 10 * time.Millisecond

	storage, cleanup := newStorageWithSessions(
		historyAt("old", retentionNow.Add(-48*time.Hour), time.Time{}),
		historyAt("new", retentionNow.Add(-time.Minute), time.Time{}),
	)
	defer cleanup()
	storage.timeGetter = func() time.Time { return retentionNow }

	storage.StartRetention(24*time.Hour, time.Hour)
	defer storage.Close()

	assert.Eventually(t, func() bool {
		all, err := storage.GetAll()
		return err == nil && len(all) == 1 && all[0].SessionID == "new"
	}, 2*time.Second, 10*time.Millisecond)
}

func TestSessionStorage_StartRetentionDisabledKeepsHistory(t *testing.T) {
	defer func(delay time.Duration) { retentionStartDelay = delay }(retentionStartDelay)
	retentionStartDelay = time.Millisecond

	storage, cleanup := newStorageWithSessions(historyAt("old", retentionNow.Add(-48*time.Hour), time.Time{}))
	defer cleanup()
	storage.timeGetter = func() time.Time { return retentionNow }

	storage.StartRetention(0, time.Hour)
	defer storage.Close()
	time.Sleep(50 * time.Millisecond)

	assert.Equal(t, []string{"old"}, storedIDs(t, storage))
}
