// Package sms bridges DIDWW SMS and Mattermost threads: each conversation between one of the
// account's numbers and a remote number is a thread in the channel the number is mapped to.
// Inbound SMS become bot replies in that thread; replies posted by users are sent back by SMS.
package sms

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/public/model"

	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
)

// ErrNoRoute means the receiving number isn't mapped to a channel.
var ErrNoRoute = errors.New("number is not mapped to a channel")

// ErrNotAllowed means the sending number isn't mapped to the channel the user is in.
var ErrNotAllowed = errors.New("number is not mapped to this channel")

// ErrInvalid means a number or the message text is malformed.
var ErrInvalid = errors.New("invalid number or message")

// ErrSentNotRecorded means the SMS went out but couldn't be recorded in its conversation
// thread. Sending it again would give the recipient the message twice.
var ErrSentNotRecorded = errors.New("SMS sent but not recorded")

// Posts is the part of pluginapi.PostService the service uses.
type Posts interface {
	CreatePost(post *model.Post) error
	GetPost(postID string) (*model.Post, error)
	DeletePost(postID string) error
	AddReaction(reaction *model.Reaction) error
	SendEphemeralPost(userID string, post *model.Post)
}

// Users is the part of pluginapi.UserService the service uses.
type Users interface {
	Get(userID string) (*model.User, error)
}

// Logger is the part of pluginapi.LogService the service uses.
type Logger interface {
	Warn(message string, keyValuePairs ...any)
	Error(message string, keyValuePairs ...any)
}

// Inbound is one SMS delivered by a DIDWW SMS HTTP IN trunk.
type Inbound struct {
	ID   string
	From string
	To   string
	Text string
}

const (
	sendTimeout = 45 * time.Second
	// lockTimeout bounds the wait for another node creating the same conversation thread.
	lockTimeout = 10 * time.Second
)

type Service struct {
	posts  Posts
	users  Users
	store  kvstore.KVStore
	log    Logger
	sender func() (didww.SMSSender, error)
	botID  func() string

	mappingsLock      sync.Mutex
	mappingsByChannel map[string][]string
	mappingsExpire    time.Time

	// roots caches thread root ID -> conversation, so replies in other threads don't each
	// cost a KV read. A root's conversation never changes (remapping starts a new thread),
	// so found entries don't expire; roots that aren't SMS threads expire after
	// notThreadTTL, in case the lookup raced the save of a thread being created.
	rootsLock sync.Mutex
	roots     map[string]rootEntry
	now       func() time.Time
}

type rootEntry struct {
	conv    *kvstore.Conversation // nil: not an SMS thread
	expires time.Time             // zero for found conversations
}

const (
	notThreadTTL = 5 * time.Minute
	// maxCachedRoots bounds the cache; when it's full the cache starts over.
	maxCachedRoots = 10000
)

// mappingCacheTTL bounds how long the not-sent hint can lag behind a map or unmap.
const mappingCacheTTL = 30 * time.Second

func NewService(posts Posts, users Users, store kvstore.KVStore, log Logger, sender func() (didww.SMSSender, error), botID func() string) *Service {
	return &Service{posts: posts, users: users, store: store, log: log, sender: sender, botID: botID, now: time.Now}
}

// HandleInbound posts an inbound SMS into its conversation thread. It returns nil for
// duplicates, ErrNoRoute for unmapped numbers, and other errors when the message should be
// redelivered.
func (s *Service) HandleInbound(msg Inbound) error {
	did := didww.NormalizeNumber(msg.To)
	// The sender can be a name, such as a bank's, instead of a number.
	remote := didww.NormalizeSender(msg.From)
	if !didww.IsValidNumber(did) || remote == "" || len(remote) > 32 {
		return ErrInvalid
	}

	if msg.ID != "" {
		isNew, err := s.store.MarkSMSSeen(msg.ID)
		if err != nil {
			return err
		}
		if !isNew {
			return nil
		}
	}

	err := s.deliverInbound(did, remote, msg.Text)
	if err != nil && !errors.Is(err, ErrNoRoute) && msg.ID != "" {
		// Let DIDWW's retry go through.
		if forgetErr := s.store.ForgetSMS(msg.ID); forgetErr != nil {
			s.log.Warn("Failed to clear SMS dedupe mark", "err", forgetErr.Error())
		}
	}
	return err
}

func (s *Service) deliverInbound(did, remote, text string) error {
	channelID, err := s.store.GetChannelForNumber(did)
	if err != nil {
		return err
	}
	if channelID == "" {
		return ErrNoRoute
	}

	conv, err := s.ensureConversation(did, remote, channelID)
	if err != nil {
		return err
	}

	post := &model.Post{
		UserId:    s.botID(),
		ChannelId: conv.ChannelID,
		RootId:    conv.RootID,
		Message:   fmt.Sprintf("**%s:** %s", didww.FormatNumber(remote), NeutralizeMentions(EscapeMarkdown(text))),
	}
	post.AddProp("didww_sms_direction", "in")
	return s.posts.CreatePost(post)
}

// ensureConversation returns the conversation thread for did and remote in channelID,
// starting a new thread if there's none, its root was deleted, or the number was remapped.
func (s *Service) ensureConversation(did, remote, channelID string) (*kvstore.Conversation, error) {
	// The lock is cluster-wide: two messages from one number arriving on different nodes
	// must not each start a thread.
	ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
	defer cancel()
	unlock, err := s.store.LockConversation(ctx, did, remote)
	if err != nil {
		return nil, err
	}
	defer unlock()

	conv, err := s.store.GetConversation(did, remote)
	if err != nil {
		return nil, err
	}
	if conv != nil && conv.ChannelID == channelID {
		if root, getErr := s.posts.GetPost(conv.RootID); getErr == nil && root.DeleteAt == 0 {
			if err := s.repairRootRecord(conv); err != nil {
				return nil, err
			}
			return conv, nil
		}
	}

	hint := "Reply in this thread to answer by SMS."
	if didww.IsSenderID(remote) {
		hint = "The sender uses a name instead of a phone number, so replies can't be sent by SMS."
	}
	root := &model.Post{
		UserId:    s.botID(),
		ChannelId: channelID,
		Message: fmt.Sprintf("#### :iphone: SMS conversation with %s\nOn DIDWW number **%s**. %s",
			didww.FormatNumber(remote), didww.FormatNumber(did), hint),
	}
	root.AddProp("didww_sms_did", did)
	root.AddProp("didww_sms_remote", remote)
	if err := s.posts.CreatePost(root); err != nil {
		return nil, err
	}

	conv = &kvstore.Conversation{DID: did, Remote: remote, ChannelID: channelID, RootID: root.Id}
	if err := s.store.SaveConversation(conv); err != nil {
		// Unless the conversation now points at the new thread, the next message would
		// start another one and leave this one behind, empty.
		if saved, getErr := s.store.GetConversation(did, remote); getErr != nil || saved == nil || saved.RootID != root.Id {
			if delErr := s.posts.DeletePost(root.Id); delErr != nil {
				return nil, errors.Join(err, delErr)
			}
		}
		return nil, err
	}
	s.cacheRoot(root.Id, conv)
	return conv, nil
}

// repairRootRecord saves the conversation again if the record that finds it by thread root
// is missing, which happens when saving failed halfway. Without that record, replies in the
// thread aren't recognized and never go out. The lookup is cached, so a healthy conversation
// costs one read per node.
func (s *Service) repairRootRecord(conv *kvstore.Conversation) error {
	byRoot, err := s.conversationByRoot(conv.RootID)
	if err != nil || byRoot != nil {
		return err
	}
	if err := s.store.SaveConversation(conv); err != nil {
		return err
	}
	s.cacheRoot(conv.RootID, conv)
	return nil
}

// conversationByRoot returns the conversation whose thread starts at rootID, or nil if
// rootID isn't an SMS thread.
func (s *Service) conversationByRoot(rootID string) (*kvstore.Conversation, error) {
	s.rootsLock.Lock()
	entry, ok := s.roots[rootID]
	s.rootsLock.Unlock()
	if ok && (entry.expires.IsZero() || s.now().Before(entry.expires)) {
		return entry.conv, nil
	}

	conv, err := s.store.GetConversationByRoot(rootID)
	if err != nil {
		return nil, err
	}
	s.cacheRoot(rootID, conv)
	return conv, nil
}

func (s *Service) cacheRoot(rootID string, conv *kvstore.Conversation) {
	entry := rootEntry{conv: conv}
	if conv == nil {
		entry.expires = s.now().Add(notThreadTTL)
	}
	s.rootsLock.Lock()
	defer s.rootsLock.Unlock()
	if s.roots == nil || len(s.roots) >= maxCachedRoots {
		s.roots = make(map[string]rootEntry)
	}
	s.roots[rootID] = entry
}

// HandlePosted sends a user's reply in a conversation thread to the remote number. It is
// called from MessageHasBeenPosted for every post, so it returns early for everything else.
// Other posts in a channel with a mapped number get a private hint that they weren't sent.
func (s *Service) HandlePosted(post *model.Post) {
	if post.UserId == s.botID() || post.IsSystemMessage() || (post.Message == "" && len(post.FileIds) == 0) {
		return
	}

	var conv *kvstore.Conversation
	if post.RootId != "" {
		var err error
		if conv, err = s.conversationByRoot(post.RootId); err != nil {
			s.log.Error("Failed to look up SMS conversation", "err", err.Error())
			return
		}
	}
	// The thread must still live in the channel the number is mapped to; post.ChannelId is
	// set by the server, so a post can't claim another channel's conversation.
	if conv == nil || conv.ChannelID != post.ChannelId {
		s.hintNotSent(post)
		return
	}

	author, err := s.users.Get(post.UserId)
	if err != nil || author.IsBot {
		// Other bots and integrations don't send SMS.
		return
	}

	if didww.IsSenderID(conv.Remote) {
		s.notify(post, "This sender uses a name instead of a phone number, so the reply was not sent by SMS.")
		return
	}

	mappedChannel, err := s.store.GetChannelForNumber(conv.DID)
	if err != nil || mappedChannel != post.ChannelId {
		s.notify(post, "This number is no longer mapped to this channel, so the reply was not sent by SMS.")
		return
	}

	if post.Message == "" {
		s.notify(post, "Nothing was sent by SMS: an SMS can't carry files. Add text to answer by SMS.")
		return
	}

	if err := s.send(conv.DID, conv.Remote, post.Message); err != nil {
		s.notifySendError(post, err)
		return
	}
	if err := s.posts.AddReaction(&model.Reaction{UserId: s.botID(), PostId: post.Id, EmojiName: "white_check_mark"}); err != nil {
		s.log.Warn("Failed to mark SMS reply as sent", "err", err.Error())
	}
	if len(post.FileIds) > 0 {
		s.notify(post, "The text was sent by SMS, but the attached files were not: an SMS can't carry files.")
	}
}

// hintNotSent tells the author of a post outside SMS threads, in a channel with a mapped
// number, that the post stayed in Mattermost. Without it a channel post looks like an answer.
func (s *Service) hintNotSent(post *model.Post) {
	if post.GetProp(model.PostPropsFromWebhook) == "true" {
		return
	}
	numbers, err := s.numbersInChannel(post.ChannelId)
	if err != nil {
		s.log.Warn("Failed to list number mappings", "err", err.Error())
		return
	}
	if len(numbers) == 0 {
		return
	}
	if author, err := s.users.Get(post.UserId); err != nil || author.IsBot {
		return
	}

	formatted := make([]string, len(numbers))
	for i, n := range numbers {
		formatted[i] = didww.FormatNumber(n)
	}
	s.notify(post, fmt.Sprintf("This message was **not sent by SMS**. To answer an SMS, reply in its conversation thread, "+
		"or start one with `/didww sms <from-number> <to-number> <message>`. SMS numbers in this channel: %s.",
		strings.Join(formatted, ", ")))
}

// numbersInChannel returns the numbers mapped to channelID from a cache refreshed every
// mappingCacheTTL, so posts in other channels don't each cost a KV scan.
func (s *Service) numbersInChannel(channelID string) ([]string, error) {
	s.mappingsLock.Lock()
	defer s.mappingsLock.Unlock()

	if s.mappingsByChannel == nil || time.Now().After(s.mappingsExpire) {
		mappings, err := s.store.ListMappings()
		if err != nil {
			return nil, err
		}
		byChannel := make(map[string][]string, len(mappings))
		for number, channel := range mappings {
			byChannel[channel] = append(byChannel[channel], number)
		}
		for _, numbers := range byChannel {
			sort.Strings(numbers)
		}
		s.mappingsByChannel = byChannel
		s.mappingsExpire = time.Now().Add(mappingCacheTTL)
	}
	return s.mappingsByChannel[channelID], nil
}

// Start sends a first SMS from did to remote on behalf of userID and records it in a
// conversation thread in channelID. did must be mapped to channelID. Once the SMS is out,
// any failure is an ErrSentNotRecorded, so the caller doesn't invite the user to send again.
func (s *Service) Start(userID, channelID, did, remote, text string) (*kvstore.Conversation, error) {
	did = didww.NormalizeNumber(did)
	remote = didww.NormalizeNumber(remote)
	if !didww.IsValidNumber(did) || !didww.IsValidNumber(remote) || strings.TrimSpace(text) == "" {
		return nil, ErrInvalid
	}

	mappedChannel, err := s.store.GetChannelForNumber(did)
	if err != nil {
		return nil, err
	}
	if mappedChannel != channelID {
		return nil, ErrNotAllowed
	}

	if err = s.send(did, remote, text); err != nil {
		return nil, err
	}

	conv, err := s.recordSent(userID, channelID, did, remote, text)
	if err != nil {
		s.log.Error("Sent an SMS but failed to record it in its conversation thread", "err", err.Error())
		return nil, fmt.Errorf("%w: %w", ErrSentNotRecorded, err)
	}
	return conv, nil
}

// recordSent posts an SMS that Start has sent into its conversation thread.
func (s *Service) recordSent(userID, channelID, did, remote, text string) (*kvstore.Conversation, error) {
	conv, err := s.ensureConversation(did, remote, channelID)
	if err != nil {
		return nil, err
	}
	// The record is a bot post, so HandlePosted doesn't send it a second time. It shows the
	// text as the recipient got it: SMS carry no formatting.
	record := &model.Post{
		UserId:    s.botID(),
		ChannelId: channelID,
		RootId:    conv.RootID,
		Message:   fmt.Sprintf("**Sent by @%s:** %s", s.username(userID), NeutralizeMentions(EscapeMarkdown(text))),
	}
	record.AddProp("didww_sms_direction", "out")
	if err := s.posts.CreatePost(record); err != nil {
		return nil, err
	}
	return conv, nil
}

func (s *Service) send(did, remote, text string) error {
	if len([]rune(text)) > didww.MaxSMSLength {
		return ErrInvalid
	}
	sender, err := s.sender()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	return sender.Send(ctx, did, remote, text)
}

func (s *Service) username(userID string) string {
	if user, err := s.users.Get(userID); err == nil {
		return user.Username
	}
	return "unknown"
}

func (s *Service) notifySendError(post *model.Post, err error) {
	switch {
	case errors.Is(err, didww.ErrNotConfigured):
		s.notify(post, "SMS sending isn't configured. Ask a system admin to set the SMS OUT credentials in the DIDWW plugin settings.")
	case errors.Is(err, didww.ErrInvalidEndpoint):
		s.log.Warn("SMS OUT endpoint setting is invalid", "err", err.Error())
		s.notify(post, InvalidEndpointMessage)
	case errors.Is(err, ErrInvalid):
		s.notify(post, fmt.Sprintf("The reply was not sent: SMS replies are limited to %d characters.", didww.MaxSMSLength))
	case errors.Is(err, didww.ErrRejected):
		s.log.Warn("DIDWW rejected an SMS", "err", err.Error())
		s.notify(post, "DIDWW rejected the SMS. Check that the number can send SMS and that the SMS OUT trunk allows this server's IP.")
	case errors.Is(err, didww.ErrUnconfirmed):
		s.log.Warn("SMS delivery to DIDWW unconfirmed", "err", err.Error())
		s.notify(post, UnconfirmedMessage)
	default:
		s.log.Error("Failed to send SMS", "err", err.Error())
		s.notify(post, "The reply could not be sent by SMS. Try again later.")
	}
}

// UnconfirmedMessage warns that resending may give the recipient the SMS twice.
const UnconfirmedMessage = "DIDWW didn't confirm the SMS: it may or may not have been sent. Check with the recipient before sending it again, or they may get it twice."

// InvalidEndpointMessage tells a user that the SMS wasn't sent because of a plugin setting.
const InvalidEndpointMessage = "The SMS was not sent: the SMS OUT endpoint in the DIDWW plugin settings is invalid. Ask a system admin to correct it."

func (s *Service) notify(post *model.Post, message string) {
	s.posts.SendEphemeralPost(post.UserId, &model.Post{
		UserId:    s.botID(),
		ChannelId: post.ChannelId,
		RootId:    post.RootId,
		Message:   message,
	})
}

// NeutralizeMentions keeps text from outside Mattermost from notifying people: a zero-width
// space after every "@" stops @user, @channel, @here and @all from being parsed as mentions.
func NeutralizeMentions(text string) string {
	return strings.ReplaceAll(text, "@", "@\u200b")
}
