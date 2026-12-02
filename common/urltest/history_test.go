package urltest

import (
	"strconv"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/observable"
	"github.com/stretchr/testify/require"
)

func TestHistoryChangesDeduplicateAndSkipDeletedEntries(t *testing.T) {
	storage := NewHistoryStorage()
	storage.StoreURLTestHistory("untouched", &adapter.URLTestHistory{Delay: 10})
	generation, revision := storage.HistoryVersion()
	storage.StoreURLTestHistory("proxy", &adapter.URLTestHistory{Delay: 20})
	storage.StoreURLTestHistory("gone", &adapter.URLTestHistory{Delay: 30})
	storage.DeleteURLTestHistory("gone")
	storage.StoreURLTestHistory("proxy", &adapter.URLTestHistory{Delay: 40})
	visits := 0
	latest := storage.VisitHistoryChanges(generation, revision, func(tag string, history adapter.URLTestHistory) {
		visits++
		require.Equal(t, "proxy", tag)
		require.Equal(t, uint16(40), history.Delay)
	})
	require.Equal(t, 1, visits)
	require.Equal(t, revision+3, latest)
}

func TestHistoryChangesRecoverAfterJournalWrapAndNetworkReset(t *testing.T) {
	storage := NewHistoryStorage()
	generation, revision := storage.HistoryVersion()
	for i := range historyChangeCapacity + 2 {
		storage.StoreURLTestHistory(strconv.Itoa(i), &adapter.URLTestHistory{Delay: uint16(i + 1)})
	}
	visits := 0
	latest := storage.VisitHistoryChanges(generation, revision, func(string, adapter.URLTestHistory) { visits++ })
	require.Equal(t, historyChangeCapacity+2, visits)
	visits = 0
	storage.VisitHistoryChanges(generation, latest-1, func(tag string, _ adapter.URLTestHistory) {
		visits++
		require.Equal(t, strconv.Itoa(historyChangeCapacity+1), tag)
	})
	require.Equal(t, 1, visits)

	storage.ResetNetwork()
	storage.StoreURLTestHistory("new-network", &adapter.URLTestHistory{Delay: 55})
	storage.VisitHistoryChanges(generation, latest, func(string, adapter.URLTestHistory) {
		t.Fatal("old network received changes")
	})
	visits = 0
	storage.VisitHistoryChanges(generation+1, latest, func(tag string, _ adapter.URLTestHistory) {
		visits++
		require.Equal(t, "new-network", tag)
	})
	require.Equal(t, 1, visits)
}

func TestHistoryStorageCopiesValues(t *testing.T) {
	storage := NewHistoryStorage()
	history := &adapter.URLTestHistory{Time: time.Now(), Delay: 42, Status: adapter.URLTestStatusAvailable}
	storage.StoreURLTestHistory("proxy", history)
	history.Delay = 99

	loaded := storage.LoadURLTestHistory("proxy")
	require.NotNil(t, loaded)
	require.Equal(t, uint16(42), loaded.Delay)
	loaded.Delay = 7
	require.Equal(t, uint16(42), storage.LoadURLTestHistory("proxy").Delay)
}

func TestHistoryStorageTreatsNilAsDelete(t *testing.T) {
	storage := NewHistoryStorage()
	storage.StoreURLTestHistory("proxy", &adapter.URLTestHistory{Delay: 42})
	storage.StoreURLTestHistory("proxy", nil)
	require.Nil(t, storage.LoadURLTestHistory("proxy"))
}

func TestSelectionUpdateHookIgnoresIndividualResults(t *testing.T) {
	storage := NewHistoryStorage()
	updates := observable.NewSubscriber[struct{}](4)
	selectionUpdates := observable.NewSubscriber[struct{}](4)
	storage.AddUpdateHook(updates)
	storage.AddSelectionUpdateHook(selectionUpdates)
	updateSubscription, _ := updates.Subscription()
	selectionSubscription, _ := selectionUpdates.Subscription()

	storage.StoreURLTestHistory("proxy", &adapter.URLTestHistory{Delay: 42})
	requireReceivesUpdate(t, updateSubscription)
	requireNoUpdate(t, selectionSubscription)

	storage.NotifyUpdated()
	requireReceivesUpdate(t, updateSubscription)
	requireReceivesUpdate(t, selectionSubscription)
}

func TestHistoryStorageExternalManagerFlag(t *testing.T) {
	storage := NewHistoryStorage()
	require.False(t, storage.ExternallyManaged())
	storage.SetExternallyManaged(true)
	require.True(t, storage.ExternallyManaged())
}

func requireReceivesUpdate(t *testing.T, subscription <-chan struct{}) {
	t.Helper()
	select {
	case <-subscription:
	case <-time.After(time.Second):
		t.Fatal("expected update notification")
	}
}

func requireNoUpdate(t *testing.T, subscription <-chan struct{}) {
	t.Helper()
	select {
	case <-subscription:
		t.Fatal("unexpected update notification")
	default:
	}
}
