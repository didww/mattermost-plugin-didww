// Package calls turns DIDWW Voice IN call events and CDRs into channel notifications. A call's
// start, connect and end events update a single post in the channel its DID is mapped to.
package calls

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/mattermost/mattermost/server/public/model"

	"github.com/didww/mattermost-plugin-didww/server/didww"
	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
)

// Event types sent by DIDWW Voice IN Call Events.
const (
	TypeStart   = "incoming-call-start-event"
	TypeConnect = "incoming-call-connect-event"
	TypeEnd     = "incoming-call-end-event"
	TypeCDR     = "inbound-cdr"
)

// Attributes are the fields of a call event or inbound CDR the plugin uses.
type Attributes struct {
	DIDNumber   string  `json:"did_number"`
	SrcNumber   string  `json:"src_number"`
	TimeStart   string  `json:"time_start"`
	TimeConnect *string `json:"time_connect"`
	Duration    int     `json:"duration"`
	IsLastCDR   *bool   `json:"is_last_cdr"`
}

// Event is one DIDWW call event or CDR.
type Event struct {
	Type       string     `json:"type"`
	ID         string     `json:"id"`
	Attributes Attributes `json:"attributes"`
}

// Posts is the part of pluginapi.PostService the service uses.
type Posts interface {
	CreatePost(post *model.Post) error
	GetPost(postID string) (*model.Post, error)
	UpdatePost(post *model.Post) error
	DeletePost(postID string) error
}

type Service struct {
	posts Posts
	store kvstore.KVStore
	botID func() string

	// lock serializes events on this node so a call's events don't race to create two posts.
	lock sync.Mutex
}

func NewService(posts Posts, store kvstore.KVStore, botID func() string) *Service {
	return &Service{posts: posts, store: store, botID: botID}
}

// Handle processes one event. Unknown types, outbound events and unmapped DIDs are ignored.
func (s *Service) Handle(ev Event) error {
	switch ev.Type {
	case TypeStart, TypeConnect, TypeEnd:
		return s.handleCallEvent(ev)
	case TypeCDR:
		return s.handleCDR(ev)
	default:
		return nil
	}
}

func (s *Service) channelFor(didNumber string) (string, string, error) {
	did := didww.NormalizeNumber(didNumber)
	if did == "" {
		return "", "", nil
	}
	channelID, err := s.store.GetChannelForNumber(did)
	return did, channelID, err
}

func (s *Service) handleCallEvent(ev Event) error {
	if ev.ID == "" || len(ev.ID) > 256 {
		return nil
	}
	s.lock.Lock()
	defer s.lock.Unlock()

	call, err := s.store.GetCall(ev.ID)
	if err != nil {
		return err
	}
	if call == nil {
		// A call that is already posted keeps its channel, so unmapping the number while it
		// lasts doesn't leave the post saying "ringing" or "in progress" for good.
		did, channelID, chErr := s.channelFor(ev.Attributes.DIDNumber)
		if chErr != nil || channelID == "" {
			return chErr
		}
		call = &kvstore.Call{ChannelID: channelID, DID: did}
	}
	if caller := didww.NormalizeNumber(ev.Attributes.SrcNumber); caller != "" {
		call.Caller = caller
	}
	if call.StartedAt == "" {
		call.StartedAt = ev.Attributes.TimeStart
	}

	// Events can arrive out of order; never move a call backwards.
	switch ev.Type {
	case TypeConnect:
		call.Connected = true
	case TypeEnd:
		call.Ended = true
		call.Duration = ev.Attributes.Duration
		if ev.Attributes.TimeConnect != nil && *ev.Attributes.TimeConnect != "" {
			call.Connected = true
		}
	}

	return s.postAndSave(ev.ID, call)
}

func (s *Service) handleCDR(ev Event) error {
	// A call that was redirected has one CDR per routing attempt; only the last one is final.
	if ev.Attributes.IsLastCDR != nil && !*ev.Attributes.IsLastCDR {
		return nil
	}
	if ev.ID == "" || len(ev.ID) > 256 {
		return nil
	}
	did, channelID, err := s.channelFor(ev.Attributes.DIDNumber)
	if err != nil || channelID == "" {
		return err
	}

	s.lock.Lock()
	defer s.lock.Unlock()

	// DIDWW resends a whole batch after an error response; skip the CDRs already posted.
	existing, err := s.store.GetCall(ev.ID)
	if err != nil || existing != nil {
		return err
	}
	call := &kvstore.Call{
		ChannelID: channelID,
		DID:       did,
		Caller:    didww.NormalizeNumber(ev.Attributes.SrcNumber),
		Ended:     true,
		Connected: ev.Attributes.TimeConnect != nil && *ev.Attributes.TimeConnect != "",
		Duration:  ev.Attributes.Duration,
	}
	return s.postAndSave(ev.ID, call)
}

// postAndSave creates or updates the call's post, then saves the call record. If the record
// can't be saved after a new post was created, the post is deleted again: otherwise DIDWW's
// redelivery of the event wouldn't find the post ID and would post the call a second time.
func (s *Service) postAndSave(eventID string, call *kvstore.Call) error {
	created, err := s.upsertPost(call)
	if err != nil {
		return err
	}
	if err = s.store.SaveCall(eventID, call); err != nil {
		if created {
			if delErr := s.posts.DeletePost(call.PostID); delErr != nil {
				return errors.Join(err, delErr)
			}
		}
		return err
	}
	return nil
}

// upsertPost updates the call's post, or creates one and reports that it did.
func (s *Service) upsertPost(call *kvstore.Call) (bool, error) {
	message := Render(call)

	if call.PostID != "" {
		post, err := s.posts.GetPost(call.PostID)
		if err == nil && post.DeleteAt == 0 {
			if post.Message == message {
				return false, nil
			}
			post.Message = message
			return false, s.posts.UpdatePost(post)
		}
		// The post was deleted; start a new one.
	}

	post := &model.Post{UserId: s.botID(), ChannelId: call.ChannelID, Message: message}
	post.AddProp("didww_call_did", call.DID)
	if err := s.posts.CreatePost(post); err != nil {
		return false, err
	}
	call.PostID = post.Id
	return true, nil
}

// Render is the notification text for a call's current state.
func Render(call *kvstore.Call) string {
	caller := "an unknown number"
	if call.Caller != "" {
		caller = "**" + didww.FormatNumber(call.Caller) + "**"
	}
	did := "**" + didww.FormatNumber(call.DID) + "**"

	switch {
	case call.Ended && call.Connected:
		return fmt.Sprintf(":telephone_receiver: Call from %s to %s, answered, lasted %s", caller, did, formatDuration(call.Duration))
	case call.Ended:
		return fmt.Sprintf(":x: Missed call from %s to %s", caller, did)
	case call.Connected:
		return fmt.Sprintf(":telephone_receiver: Call from %s to %s, answered, in progress", caller, did)
	default:
		return fmt.Sprintf(":telephone: Incoming call from %s to %s, ringing", caller, did)
	}
}

func formatDuration(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	h, m, s := seconds/3600, seconds%3600/60, seconds%60
	parts := []string{}
	if h > 0 {
		parts = append(parts, fmt.Sprintf("%dh", h))
	}
	if m > 0 {
		parts = append(parts, fmt.Sprintf("%dm", m))
	}
	if s > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("%ds", s))
	}
	return strings.Join(parts, " ")
}
