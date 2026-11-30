package calls

import (
	"testing"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore/kvstoretest"
	"github.com/didww/mattermost-plugin-didww/server/testutil"
)

const did = "123456789123"

func newService(t *testing.T) (*Service, *testutil.Posts, string) {
	t.Helper()
	posts := testutil.NewPosts()
	store := kvstoretest.New()
	channelID := model.NewId()
	require.NoError(t, store.SetChannelForNumber(did, channelID))
	botID := model.NewId()
	return NewService(posts, store, func() string { return botID }), posts, channelID
}

func event(typ, id string, attrs Attributes) Event {
	if attrs.DIDNumber == "" {
		attrs.DIDNumber = did
	}
	return Event{Type: typ, ID: id, Attributes: attrs}
}

func TestCallLifecycle(t *testing.T) {
	t.Run("answered call updates one post", func(t *testing.T) {
		svc, posts, channelID := newService(t)
		require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{SrcNumber: "111111222222"})))
		require.NoError(t, svc.Handle(event(TypeConnect, "c1", Attributes{})))
		require.NoError(t, svc.Handle(event(TypeEnd, "c1", Attributes{TimeConnect: new("2020-03-05T11:05:38Z"), Duration: 69})))

		require.Len(t, posts.Created, 1)
		post := posts.ByID[posts.Created[0].Id]
		assert.Equal(t, channelID, post.ChannelId)
		assert.Contains(t, post.Message, "+111111222222")
		assert.Contains(t, post.Message, "answered, lasted 1m 9s")
		assert.Len(t, posts.Updated, 2)
	})

	t.Run("unanswered call is reported as missed", func(t *testing.T) {
		svc, posts, _ := newService(t)
		require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{SrcNumber: "111"})))
		require.NoError(t, svc.Handle(event(TypeEnd, "c1", Attributes{TimeConnect: nil, Duration: 0})))

		require.Len(t, posts.Created, 1)
		assert.Contains(t, posts.ByID[posts.Created[0].Id].Message, "Missed call")
	})

	t.Run("late events don't reopen an ended call", func(t *testing.T) {
		svc, posts, _ := newService(t)
		require.NoError(t, svc.Handle(event(TypeEnd, "c1", Attributes{SrcNumber: "111"})))
		require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{SrcNumber: "111"})))

		require.Len(t, posts.Created, 1)
		assert.Contains(t, posts.ByID[posts.Created[0].Id].Message, "Missed call")
	})

	t.Run("a call ends in its post even if the number is unmapped meanwhile", func(t *testing.T) {
		svc, posts, _ := newService(t)
		require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{SrcNumber: "111"})))
		for number := range svc.store.(*kvstoretest.Mem).Mappings {
			require.NoError(t, svc.store.DeleteChannelForNumber(number))
		}
		require.NoError(t, svc.Handle(event(TypeEnd, "c1", Attributes{})))

		require.Len(t, posts.Created, 1)
		assert.Contains(t, posts.ByID[posts.Created[0].Id].Message, "Missed call")
	})

	t.Run("unmapped numbers and outbound events are ignored", func(t *testing.T) {
		svc, posts, _ := newService(t)
		require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{DIDNumber: "999999999"})))
		require.NoError(t, svc.Handle(event("outbound-call-start-event", "c2", Attributes{})))
		assert.Empty(t, posts.Created)
	})
}

func TestCDR(t *testing.T) {
	svc, posts, _ := newService(t)
	require.NoError(t, svc.Handle(event(TypeCDR, "r1", Attributes{SrcNumber: "123", IsLastCDR: new(false)})))
	assert.Empty(t, posts.Created, "intermediate routing attempts are skipped")

	require.NoError(t, svc.Handle(event(TypeCDR, "r2", Attributes{SrcNumber: "123", IsLastCDR: new(true), TimeConnect: new("2025-02-14T14:36:58"), Duration: 9})))
	require.Len(t, posts.Created, 1)
	assert.Contains(t, posts.Created[0].Message, "lasted 9s")

	// A resent batch doesn't post the same CDR twice.
	require.NoError(t, svc.Handle(event(TypeCDR, "r2", Attributes{SrcNumber: "123", IsLastCDR: new(true), Duration: 9})))
	assert.Len(t, posts.Created, 1)
}

func TestRender(t *testing.T) {
	assert.Contains(t, Render(&kvstore.Call{DID: did}), "an unknown number")
	assert.Contains(t, Render(&kvstore.Call{DID: did, Caller: "1", Connected: true}), "in progress")
	for seconds, want := range map[int]string{0: "0s", 59: "59s", 60: "1m", 3600: "1h", 3661: "1h 1m 1s"} {
		assert.Equal(t, want, formatDuration(seconds))
	}
}

func TestRedeliveryAfterSaveFailure(t *testing.T) {
	for name, ev := range map[string]Event{
		"call event": event(TypeStart, "c1", Attributes{SrcNumber: "111111222222"}),
		"CDR":        event(TypeCDR, "r1", Attributes{SrcNumber: "111111222222", IsLastCDR: new(true)}),
	} {
		t.Run(name, func(t *testing.T) {
			posts := testutil.NewPosts()
			store := kvstoretest.New()
			require.NoError(t, store.SetChannelForNumber(did, model.NewId()))
			botID := model.NewId()
			svc := NewService(posts, store, func() string { return botID })

			store.FailSaveCall = true
			require.Error(t, svc.Handle(ev))
			require.Len(t, posts.Created, 1)
			assert.Equal(t, []string{posts.Created[0].Id}, posts.Deleted, "the unsaved post is removed")

			// DIDWW redelivers the event after the error response.
			store.FailSaveCall = false
			require.NoError(t, svc.Handle(ev))

			var live []*model.Post
			for _, p := range posts.ByID {
				if p.DeleteAt == 0 {
					live = append(live, p)
				}
			}
			require.Len(t, live, 1)
			call, err := store.GetCall(ev.ID)
			require.NoError(t, err)
			assert.Equal(t, live[0].Id, call.PostID)
		})
	}
}

func TestUpdateSaveFailureKeepsPost(t *testing.T) {
	posts := testutil.NewPosts()
	store := kvstoretest.New()
	require.NoError(t, store.SetChannelForNumber(did, model.NewId()))
	botID := model.NewId()
	svc := NewService(posts, store, func() string { return botID })

	require.NoError(t, svc.Handle(event(TypeStart, "c1", Attributes{SrcNumber: "111"})))
	store.FailSaveCall = true
	require.Error(t, svc.Handle(event(TypeConnect, "c1", Attributes{})))
	assert.Empty(t, posts.Deleted, "an existing post is only updated, never deleted")

	store.FailSaveCall = false
	require.NoError(t, svc.Handle(event(TypeConnect, "c1", Attributes{})))
	require.Len(t, posts.Created, 1)
	assert.Contains(t, posts.ByID[posts.Created[0].Id].Message, "in progress")
}
