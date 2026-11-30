package sms

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore/kvstoretest"
	"github.com/didww/mattermost-plugin-didww/server/testutil"
)

const (
	did    = "12125551234"
	remote = "15551234567"
)

type sentSMS struct{ from, to, text string }

type fakeSender struct {
	sent []sentSMS
	err  error
}

func (f *fakeSender) Send(_ context.Context, from, to, text string) error {
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, sentSMS{from, to, text})
	return nil
}

type env struct {
	svc       *Service
	posts     *testutil.Posts
	users     *testutil.Users
	store     *kvstoretest.Mem
	sender    *fakeSender
	botID     string
	channelID string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		posts:     testutil.NewPosts(),
		users:     testutil.NewUsers(),
		store:     kvstoretest.New(),
		sender:    &fakeSender{},
		channelID: model.NewId(),
	}
	e.botID = e.users.Add("didww", true, false)
	require.NoError(t, e.store.SetChannelForNumber(did, e.channelID))
	e.svc = NewService(e.posts, e.users, e.store, testutil.Logger{},
		func() (didww.SMSSender, error) { return e.sender, nil },
		func() string { return e.botID })
	return e
}

func TestHandleInbound(t *testing.T) {
	t.Run("starts a thread and posts the message in it", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u1", From: "+" + remote, To: "+" + did, Text: "hi @channel"}))
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u2", From: remote, To: did, Text: "second"}))

		require.Len(t, e.posts.Created, 3)
		root := e.posts.Created[0]
		assert.Equal(t, e.channelID, root.ChannelId)
		assert.Empty(t, root.RootId)
		assert.Equal(t, e.botID, root.UserId)
		for _, reply := range e.posts.Created[1:] {
			assert.Equal(t, root.Id, reply.RootId)
		}
		assert.Contains(t, e.posts.Created[1].Message, "hi @\u200bchannel")
	})

	t.Run("ignores redeliveries", func(t *testing.T) {
		e := newEnv(t)
		msg := Inbound{ID: "u1", From: remote, To: did, Text: "hi"}
		require.NoError(t, e.svc.HandleInbound(msg))
		require.NoError(t, e.svc.HandleInbound(msg))
		assert.Len(t, e.posts.Created, 2)
	})

	t.Run("rejects unmapped numbers", func(t *testing.T) {
		e := newEnv(t)
		err := e.svc.HandleInbound(Inbound{ID: "u1", From: remote, To: "4930123456", Text: "hi"})
		assert.ErrorIs(t, err, ErrNoRoute)
		assert.Empty(t, e.posts.Created)
	})

	t.Run("lets DIDWW retry when posting fails", func(t *testing.T) {
		e := newEnv(t)
		e.posts.FailCreate = true
		msg := Inbound{ID: "u1", From: remote, To: did, Text: "hi"}
		require.Error(t, e.svc.HandleInbound(msg))

		e.posts.FailCreate = false
		require.NoError(t, e.svc.HandleInbound(msg))
		assert.Len(t, e.posts.Created, 2)
	})

	t.Run("starts a new thread when the root was deleted", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u1", From: remote, To: did, Text: "one"}))
		e.posts.Delete(e.posts.Created[0].Id)
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u2", From: remote, To: did, Text: "two"}))

		require.Len(t, e.posts.Created, 4)
		assert.Equal(t, e.posts.Created[2].Id, e.posts.Created[3].RootId)
	})

	t.Run("rejects invalid numbers", func(t *testing.T) {
		e := newEnv(t)
		assert.ErrorIs(t, e.svc.HandleInbound(Inbound{From: remote, To: "abc", Text: "x"}), ErrInvalid)
		assert.ErrorIs(t, e.svc.HandleInbound(Inbound{From: "***", To: did, Text: "x"}), ErrInvalid)
	})

	t.Run("posts SMS from a sender name in a thread of its own", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u1", From: "Google", To: did, Text: "Your code is 123456"}))
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u2", From: "Google", To: did, Text: "Your code is 654321"}))
		require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u3", From: "AMZN2", To: did, Text: "Delivered"}))

		require.Len(t, e.posts.Created, 5)
		google, amazon := e.posts.Created[0], e.posts.Created[3]
		assert.Contains(t, google.Message, "SMS conversation with Google")
		assert.Contains(t, google.Message, "replies can't be sent")
		assert.Equal(t, google.Id, e.posts.Created[1].RootId)
		assert.Equal(t, google.Id, e.posts.Created[2].RootId)
		assert.Contains(t, e.posts.Created[1].Message, "**Google:** Your code is 123456")
		assert.Contains(t, amazon.Message, "SMS conversation with AMZN2")
		assert.Equal(t, amazon.Id, e.posts.Created[4].RootId)
	})
}

func TestConversationSaveFailures(t *testing.T) {
	t.Run("a half-saved conversation is repaired, so replies in its thread go out", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)
		msg := Inbound{ID: "u1", From: remote, To: did, Text: "hi"}

		e.store.FailSaveConversation = "root"
		require.Error(t, e.svc.HandleInbound(msg))
		e.store.FailSaveConversation = ""
		require.NoError(t, e.svc.HandleInbound(msg), "DIDWW's retry")

		require.Len(t, e.posts.Created, 2, "the retry reuses the thread")
		rootID := e.posts.Created[0].Id
		assert.Empty(t, e.posts.Deleted)
		assert.Equal(t, rootID, e.posts.Created[1].RootId)

		e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "hello"})
		assert.Equal(t, []sentSMS{{did, remote, "hello"}}, e.sender.sent)
	})

	t.Run("a thread whose conversation wasn't saved is removed", func(t *testing.T) {
		e := newEnv(t)
		msg := Inbound{ID: "u1", From: remote, To: did, Text: "hi"}

		e.store.FailSaveConversation = "all"
		require.Error(t, e.svc.HandleInbound(msg))
		require.Len(t, e.posts.Created, 1)
		assert.Equal(t, []string{e.posts.Created[0].Id}, e.posts.Deleted)

		e.store.FailSaveConversation = ""
		require.NoError(t, e.svc.HandleInbound(msg), "DIDWW's retry")
		require.Len(t, e.posts.Created, 3)
		assert.Equal(t, e.posts.Created[1].Id, e.posts.Created[2].RootId)
	})
}

func TestRepliesWithFiles(t *testing.T) {
	t.Run("text is sent and the author told the files weren't", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)
		rootID := startThread(t, e)

		e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "see attached", FileIds: []string{model.NewId()}})

		assert.Equal(t, []sentSMS{{did, remote, "see attached"}}, e.sender.sent)
		assert.Len(t, e.posts.Reactions, 1)
		require.Len(t, e.posts.Ephemerals, 1)
		assert.Contains(t, e.posts.Ephemerals[0].Message, "attached files were not")
	})

	t.Run("a reply with only files isn't sent", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)
		rootID := startThread(t, e)

		e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, FileIds: []string{model.NewId()}})

		assert.Empty(t, e.sender.sent)
		assert.Empty(t, e.posts.Reactions)
		require.Len(t, e.posts.Ephemerals, 1)
		assert.Contains(t, e.posts.Ephemerals[0].Message, "Nothing was sent")
	})
}

func startThread(t *testing.T, e *env) string {
	t.Helper()
	require.NoError(t, e.svc.HandleInbound(Inbound{ID: model.NewId(), From: remote, To: did, Text: "hi"}))
	return e.posts.Created[0].Id
}

func TestHandlePosted(t *testing.T) {
	t.Run("sends a user's thread reply by SMS", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)

		reply := &model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "on my way"}
		e.svc.HandlePosted(reply)

		require.Len(t, e.sender.sent, 1)
		assert.Equal(t, sentSMS{did, remote, "on my way"}, e.sender.sent[0])
		require.Len(t, e.posts.Reactions, 1)
		assert.Equal(t, reply.Id, e.posts.Reactions[0].PostId)
	})

	t.Run("ignores bots, other threads and other channels", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)
		otherBot := e.users.Add("other-bot", true, false)

		for name, post := range map[string]*model.Post{
			"own bot":       {UserId: e.botID, ChannelId: e.channelID, RootId: rootID, Message: "x"},
			"other bot":     {UserId: otherBot, ChannelId: e.channelID, RootId: rootID, Message: "x"},
			"root post":     {UserId: userID, ChannelId: e.channelID, Message: "x"},
			"other thread":  {UserId: userID, ChannelId: e.channelID, RootId: model.NewId(), Message: "x"},
			"other channel": {UserId: userID, ChannelId: model.NewId(), RootId: rootID, Message: "x"},
		} {
			e.svc.HandlePosted(post)
			assert.Empty(t, e.sender.sent, name)
		}
	})

	t.Run("does not send after the number is unmapped", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)
		require.NoError(t, e.store.DeleteChannelForNumber(did))

		e.svc.HandlePosted(&model.Post{UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})
		assert.Empty(t, e.sender.sent)
		assert.Len(t, e.posts.Ephemerals, 1)
	})

	t.Run("tells authors of channel posts they weren't sent by SMS", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)

		for name, post := range map[string]*model.Post{
			"root post":    {UserId: userID, ChannelId: e.channelID, Message: "x"},
			"other thread": {UserId: userID, ChannelId: e.channelID, RootId: model.NewId(), Message: "x"},
		} {
			e.posts.Ephemerals = nil
			e.svc.HandlePosted(post)
			assert.Empty(t, e.sender.sent, name)
			require.Len(t, e.posts.Ephemerals, 1, name)
			assert.Equal(t, userID, e.posts.Ephemerals[0].UserId, name)
			assert.Contains(t, e.posts.Ephemerals[0].Message, "not sent by SMS", name)
			assert.Contains(t, e.posts.Ephemerals[0].Message, didww.FormatNumber(did), name)
		}

		// A sent reply gets no hint.
		e.posts.Ephemerals = nil
		e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})
		assert.Len(t, e.sender.sent, 1)
		assert.Empty(t, e.posts.Ephemerals)
	})

	t.Run("no hint in unmapped channels or for bots and webhooks", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)
		otherBot := e.users.Add("other-bot", true, false)
		webhook := &model.Post{UserId: userID, ChannelId: e.channelID, Message: "x"}
		webhook.AddProp(model.PostPropsFromWebhook, "true")

		for name, post := range map[string]*model.Post{
			"unmapped channel": {UserId: userID, ChannelId: model.NewId(), Message: "x"},
			"own bot":          {UserId: e.botID, ChannelId: e.channelID, Message: "x"},
			"other bot":        {UserId: otherBot, ChannelId: e.channelID, Message: "x"},
			"webhook":          webhook,
			"system message":   {UserId: userID, ChannelId: e.channelID, Type: model.PostTypeJoinChannel, Message: "x"},
		} {
			e.svc.HandlePosted(post)
			assert.Empty(t, e.posts.Ephemerals, name)
		}
	})

	t.Run("tells the author when sending fails", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)
		e.sender.err = errors.New("network down")

		e.svc.HandlePosted(&model.Post{UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})
		require.Len(t, e.posts.Ephemerals, 1)
		assert.Equal(t, userID, e.posts.Ephemerals[0].UserId)
		assert.Empty(t, e.posts.Reactions)
	})

	t.Run("warns against resending when delivery is unconfirmed", func(t *testing.T) {
		e := newEnv(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)
		e.sender.err = fmt.Errorf("%w: status 502", didww.ErrUnconfirmed)

		e.svc.HandlePosted(&model.Post{UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})
		require.Len(t, e.posts.Ephemerals, 1)
		assert.Equal(t, UnconfirmedMessage, e.posts.Ephemerals[0].Message)
	})
}

func TestReplyToSenderName(t *testing.T) {
	e := newEnv(t)
	userID := e.users.Add("alice", false, false)
	require.NoError(t, e.svc.HandleInbound(Inbound{ID: "u1", From: "Google", To: did, Text: "Your code is 123456"}))
	rootID := e.posts.Created[0].Id

	e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "thanks"})

	assert.Empty(t, e.sender.sent)
	assert.Empty(t, e.posts.Reactions)
	require.Len(t, e.posts.Ephemerals, 1)
	assert.Contains(t, e.posts.Ephemerals[0].Message, "not sent by SMS")
}

func TestInvalidEndpointIsExplained(t *testing.T) {
	e := newEnv(t)
	userID := e.users.Add("alice", false, false)
	rootID := startThread(t, e)
	e.svc.sender = func() (didww.SMSSender, error) {
		return nil, fmt.Errorf("%w: it must be https", didww.ErrInvalidEndpoint)
	}

	e.svc.HandlePosted(&model.Post{Id: model.NewId(), UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})

	require.Len(t, e.posts.Ephemerals, 1)
	assert.Equal(t, InvalidEndpointMessage, e.posts.Ephemerals[0].Message)
}

func TestStart(t *testing.T) {
	t.Run("reports an SMS that was sent but couldn't be recorded", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)
		e.posts.FailCreate = true

		_, err := e.svc.Start(userID, e.channelID, did, remote, "Hello")
		require.ErrorIs(t, err, ErrSentNotRecorded)
		assert.Equal(t, []sentSMS{{did, remote, "Hello"}}, e.sender.sent)
	})

	t.Run("doesn't report a failed send as sent", func(t *testing.T) {
		e := newEnv(t)
		e.sender.err = didww.ErrRejected

		_, err := e.svc.Start(e.users.Add("alice", false, false), e.channelID, did, remote, "Hello")
		require.ErrorIs(t, err, didww.ErrRejected)
		assert.NotErrorIs(t, err, ErrSentNotRecorded)
		assert.Empty(t, e.posts.Created)
	})

	t.Run("can't text a sender name", func(t *testing.T) {
		e := newEnv(t)
		_, err := e.svc.Start(model.NewId(), e.channelID, did, "Google", "Hello")
		assert.ErrorIs(t, err, ErrInvalid)
		assert.Empty(t, e.sender.sent)
	})

	t.Run("sends and records the message in a thread", func(t *testing.T) {
		e := newEnv(t)
		userID := e.users.Add("alice", false, false)

		conv, err := e.svc.Start(userID, e.channelID, "+"+did, "+"+remote, "Hello")
		require.NoError(t, err)
		assert.Equal(t, []sentSMS{{did, remote, "Hello"}}, e.sender.sent)
		require.Len(t, e.posts.Created, 2)
		assert.Equal(t, conv.RootID, e.posts.Created[1].RootId)
		assert.Equal(t, e.botID, e.posts.Created[1].UserId)
	})

	t.Run("only from numbers mapped to the channel", func(t *testing.T) {
		e := newEnv(t)
		_, err := e.svc.Start(model.NewId(), model.NewId(), did, remote, "Hello")
		assert.ErrorIs(t, err, ErrNotAllowed)
		assert.Empty(t, e.sender.sent)
	})

	t.Run("rejects overly long messages", func(t *testing.T) {
		e := newEnv(t)
		long := make([]rune, didww.MaxSMSLength+1)
		for i := range long {
			long[i] = 'a'
		}
		_, err := e.svc.Start(model.NewId(), e.channelID, did, remote, string(long))
		assert.ErrorIs(t, err, ErrInvalid)
	})
}

// countingStore counts conversation lookups by thread root.
type countingStore struct {
	*kvstoretest.Mem
	byRoot atomic.Int32
}

func (c *countingStore) GetConversationByRoot(rootID string) (*kvstore.Conversation, error) {
	c.byRoot.Add(1)
	return c.Mem.GetConversationByRoot(rootID)
}

func TestThreadLookupCache(t *testing.T) {
	newCounting := func(t *testing.T) (*env, *countingStore) {
		e := newEnv(t)
		store := &countingStore{Mem: e.store}
		e.svc = NewService(e.posts, e.users, store, testutil.Logger{},
			func() (didww.SMSSender, error) { return e.sender, nil },
			func() string { return e.botID })
		return e, store
	}

	t.Run("replies in SMS threads don't read the store", func(t *testing.T) {
		e, store := newCounting(t)
		rootID := startThread(t, e)
		userID := e.users.Add("alice", false, false)
		for range 3 {
			e.svc.HandlePosted(&model.Post{UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"})
		}
		assert.Len(t, e.sender.sent, 3)
		assert.Zero(t, store.byRoot.Load(), "the thread was cached when it was created")
	})

	t.Run("other threads are looked up once, then again after the TTL", func(t *testing.T) {
		e, store := newCounting(t)
		now := time.Now()
		e.svc.now = func() time.Time { return now }
		userID := e.users.Add("alice", false, false)
		other := &model.Post{UserId: userID, ChannelId: model.NewId(), RootId: model.NewId(), Message: "x"}

		e.svc.HandlePosted(other)
		e.svc.HandlePosted(other)
		assert.EqualValues(t, 1, store.byRoot.Load())

		now = now.Add(notThreadTTL + time.Second)
		e.svc.HandlePosted(other)
		assert.EqualValues(t, 2, store.byRoot.Load())
	})

	t.Run("a thread saved by another node is found once the miss expires", func(t *testing.T) {
		e, _ := newCounting(t)
		now := time.Now()
		e.svc.now = func() time.Time { return now }
		userID := e.users.Add("alice", false, false)
		rootID := model.NewId()
		reply := &model.Post{UserId: userID, ChannelId: e.channelID, RootId: rootID, Message: "x"}

		e.svc.HandlePosted(reply)
		require.NoError(t, e.store.SaveConversation(&kvstore.Conversation{DID: did, Remote: remote, ChannelID: e.channelID, RootID: rootID}))
		now = now.Add(notThreadTTL + time.Second)
		e.svc.HandlePosted(reply)
		assert.Len(t, e.sender.sent, 1)
	})
}

func TestConcurrentInboundStartsOneThread(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			assert.NoError(t, e.svc.HandleInbound(Inbound{ID: model.NewId(), From: remote, To: did, Text: "hi"}))
		})
	}
	wg.Wait()

	var roots int
	for _, p := range e.posts.Created {
		if p.RootId == "" {
			roots++
		}
	}
	assert.Equal(t, 1, roots)
	assert.Len(t, e.posts.Created, 11)
}
