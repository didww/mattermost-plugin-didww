package kvstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKV implements the KV calls of plugin.API in memory, with the server's semantics for
// atomic sets, so the real pluginapi and cluster code runs on top of it. Other methods panic.
type fakeKV struct {
	plugin.API
	mu   sync.Mutex
	data map[string][]byte
}

func newFakeKV() *fakeKV { return &fakeKV{data: map[string][]byte{}} }

func (f *fakeKV) KVGet(key string) ([]byte, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.data[key], nil
}

func (f *fakeKV) KVSetWithOptions(key string, value []byte, opts model.PluginKVSetOptions) (bool, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if opts.Atomic {
		current, exists := f.data[key]
		if (opts.OldValue == nil && exists) || (opts.OldValue != nil && !bytes.Equal(current, opts.OldValue)) {
			return false, nil
		}
	}
	if value == nil {
		delete(f.data, key)
	} else {
		f.data[key] = value
	}
	return true, nil
}

func (f *fakeKV) KVList(page, perPage int) ([]string, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.data))
	for k := range f.data {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	start := min(page*perPage, len(keys))
	return keys[start:min(start+perPage, len(keys))], nil
}

func (f *fakeKV) LogError(string, ...any) {}

func (f *fakeKV) put(t *testing.T, key string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	f.data[key] = data
}

func newClient(api *fakeKV) KVStore {
	return NewKVStore(pluginapi.NewClient(api, nil), api)
}

func TestMappings(t *testing.T) {
	t.Run("migrates per-number records past the first page of keys", func(t *testing.T) {
		api := newFakeKV()
		// Conversation keys sort before map_ keys, so the mappings are past the first page.
		for i := range 2*listPageSize + 10 {
			api.put(t, fmt.Sprintf("conv_%05d", i), Conversation{})
		}
		api.put(t, mappingPrefix+"12125551234", "channel1")
		api.put(t, mappingPrefix+"447520659512", "channel2")
		store := newClient(api)

		mappings, err := store.ListMappings()
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"12125551234": "channel1", "447520659512": "channel2"}, mappings)
		assert.Contains(t, api.data, mappingsKey)

		channelID, err := store.GetChannelForNumber("447520659512")
		require.NoError(t, err)
		assert.Equal(t, "channel2", channelID)
	})

	t.Run("map and unmap keep the other mappings", func(t *testing.T) {
		api := newFakeKV()
		api.put(t, mappingPrefix+"12125551234", "channel1")
		store := newClient(api)

		require.NoError(t, store.SetChannelForNumber("447520659512", "channel2"))
		require.NoError(t, store.DeleteChannelForNumber("12125551234"))
		mappings, err := store.ListMappings()
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"447520659512": "channel2"}, mappings)

		// Once migrated, an emptied record isn't migrated again from the old keys.
		require.NoError(t, store.DeleteChannelForNumber("447520659512"))
		mappings, err = store.ListMappings()
		require.NoError(t, err)
		assert.Empty(t, mappings)
	})

	t.Run("concurrent changes don't overwrite each other", func(t *testing.T) {
		store := newClient(newFakeKV())
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				assert.NoError(t, store.SetChannelForNumber(fmt.Sprintf("4420000000%02d", i), "channel"))
			})
		}
		wg.Wait()
		mappings, err := store.ListMappings()
		require.NoError(t, err)
		assert.Len(t, mappings, 20)
	})
}

func TestLockConversation(t *testing.T) {
	api := newFakeKV()
	store := newClient(api)

	unlock, err := store.LockConversation(context.Background(), "447520659512", "447520637278")
	require.NoError(t, err)

	// A second holder, as if on another node, waits for the first.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = newClient(api).LockConversation(ctx, "447520659512", "447520637278")
	require.Error(t, err)

	// Other conversations aren't blocked.
	unlockOther, err := store.LockConversation(context.Background(), "447520659512", "447700900123")
	require.NoError(t, err)
	unlockOther()

	unlock()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	unlock2, err := newClient(api).LockConversation(ctx2, "447520659512", "447520637278")
	require.NoError(t, err)
	unlock2()
}
