// Package kvstore wraps the plugin's KV records so the rest of the plugin never builds keys or
// decodes values itself.
package kvstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/pluginapi"
	"github.com/pkg/errors"
)

// Conversation links an SMS exchange between one of the account's DIDs and a remote number to
// the Mattermost thread that carries it.
type Conversation struct {
	DID       string `json:"did"`
	Remote    string `json:"remote"`
	ChannelID string `json:"channel_id"`
	RootID    string `json:"root_id"`
}

// Call tracks the notification post of an inbound call while its events arrive.
type Call struct {
	PostID    string `json:"post_id"`
	ChannelID string `json:"channel_id"`
	DID       string `json:"did"`
	Caller    string `json:"caller"`
	StartedAt string `json:"started_at,omitempty"`
	Connected bool   `json:"connected"`
	Ended     bool   `json:"ended"`
	Duration  int    `json:"duration"`
}

// PendingBuy is a number purchase waiting for the admin who requested it to confirm.
type PendingBuy struct {
	UserID string `json:"user_id"`
	SKUID  string `json:"sku_id"`
}

// KVStore is the plugin's persistent state.
type KVStore interface {
	// GetChannelForNumber returns the channel a DID is mapped to, or "".
	GetChannelForNumber(number string) (string, error)
	SetChannelForNumber(number, channelID string) error
	DeleteChannelForNumber(number string) error
	// ListMappings returns DID → channel ID for all mapped numbers.
	ListMappings() (map[string]string, error)

	GetConversation(did, remote string) (*Conversation, error)
	GetConversationByRoot(rootID string) (*Conversation, error)
	SaveConversation(conv *Conversation) error

	// MarkSMSSeen records an inbound SMS ID and reports whether it was new. DIDWW retries
	// deliveries for an hour, so IDs are kept for two.
	MarkSMSSeen(smsID string) (bool, error)
	// ForgetSMS removes the mark, so a delivery that failed to post is processed when DIDWW retries it.
	ForgetSMS(smsID string) error

	GetCall(callID string) (*Call, error)
	SaveCall(callID string, call *Call) error

	SavePendingBuy(token string, buy *PendingBuy) error
	// TakePendingBuy returns and deletes a pending purchase, or nil if it expired or was
	// already taken. Only one caller can take a given token.
	TakePendingBuy(token string) (*PendingBuy, error)
}

// Keys are capped at 150 bytes, so prefixes stay short and long IDs are hashed.
const (
	mappingPrefix = "map_"
	convPrefix    = "conv_"
	rootPrefix    = "root_"
	smsPrefix     = "sms_"
	callPrefix    = "call_"
	buyPrefix     = "buy_"

	smsSeenTTL    = 2 * time.Hour
	callTTL       = 24 * time.Hour
	pendingBuyTTL = 15 * time.Minute
	maxMappings   = 1000
)

type Client struct {
	client *pluginapi.Client
}

func NewKVStore(client *pluginapi.Client) KVStore {
	return Client{client: client}
}

func hashed(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func (kv Client) GetChannelForNumber(number string) (string, error) {
	var channelID string
	if err := kv.client.KV.Get(mappingPrefix+number, &channelID); err != nil {
		return "", errors.Wrap(err, "failed to get number mapping")
	}
	return channelID, nil
}

func (kv Client) SetChannelForNumber(number, channelID string) error {
	_, err := kv.client.KV.Set(mappingPrefix+number, channelID)
	return errors.Wrap(err, "failed to set number mapping")
}

func (kv Client) DeleteChannelForNumber(number string) error {
	return errors.Wrap(kv.client.KV.Delete(mappingPrefix+number), "failed to delete number mapping")
}

func (kv Client) ListMappings() (map[string]string, error) {
	keys, err := kv.client.KV.ListKeys(0, maxMappings, pluginapi.WithPrefix(mappingPrefix))
	if err != nil {
		return nil, errors.Wrap(err, "failed to list number mappings")
	}
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		var channelID string
		if err := kv.client.KV.Get(key, &channelID); err != nil {
			return nil, errors.Wrap(err, "failed to get number mapping")
		}
		if channelID != "" {
			out[strings.TrimPrefix(key, mappingPrefix)] = channelID
		}
	}
	return out, nil
}

func convKey(did, remote string) string {
	return convPrefix + did + "_" + remote
}

func (kv Client) GetConversation(did, remote string) (*Conversation, error) {
	return kv.getConversation(convKey(did, remote))
}

func (kv Client) GetConversationByRoot(rootID string) (*Conversation, error) {
	return kv.getConversation(rootPrefix + rootID)
}

func (kv Client) getConversation(key string) (*Conversation, error) {
	var conv *Conversation
	if err := kv.client.KV.Get(key, &conv); err != nil {
		return nil, errors.Wrap(err, "failed to get conversation")
	}
	return conv, nil
}

func (kv Client) SaveConversation(conv *Conversation) error {
	if _, err := kv.client.KV.Set(convKey(conv.DID, conv.Remote), conv); err != nil {
		return errors.Wrap(err, "failed to save conversation")
	}
	if _, err := kv.client.KV.Set(rootPrefix+conv.RootID, conv); err != nil {
		return errors.Wrap(err, "failed to save conversation root")
	}
	return nil
}

func (kv Client) MarkSMSSeen(smsID string) (bool, error) {
	// An atomic set against a nil old value only succeeds if the key doesn't exist yet.
	ok, err := kv.client.KV.Set(smsPrefix+hashed(smsID), true, pluginapi.SetAtomic(nil), pluginapi.SetExpiry(smsSeenTTL))
	if err != nil {
		return false, errors.Wrap(err, "failed to mark SMS as seen")
	}
	return ok, nil
}

func (kv Client) ForgetSMS(smsID string) error {
	return errors.Wrap(kv.client.KV.Delete(smsPrefix+hashed(smsID)), "failed to forget SMS")
}

func (kv Client) GetCall(callID string) (*Call, error) {
	var call *Call
	if err := kv.client.KV.Get(callPrefix+hashed(callID), &call); err != nil {
		return nil, errors.Wrap(err, "failed to get call")
	}
	return call, nil
}

func (kv Client) SaveCall(callID string, call *Call) error {
	_, err := kv.client.KV.Set(callPrefix+hashed(callID), call, pluginapi.SetExpiry(callTTL))
	return errors.Wrap(err, "failed to save call")
}

func (kv Client) SavePendingBuy(token string, buy *PendingBuy) error {
	_, err := kv.client.KV.Set(buyPrefix+token, buy, pluginapi.SetExpiry(pendingBuyTTL))
	return errors.Wrap(err, "failed to save pending purchase")
}

func (kv Client) TakePendingBuy(token string) (*PendingBuy, error) {
	var raw []byte
	if err := kv.client.KV.Get(buyPrefix+token, &raw); err != nil {
		return nil, errors.Wrap(err, "failed to get pending purchase")
	}
	if len(raw) == 0 {
		return nil, nil
	}
	// Compare-and-delete: if two clicks race, only one sees ok.
	ok, err := kv.client.KV.Set(buyPrefix+token, nil, pluginapi.SetAtomic(raw))
	if err != nil {
		return nil, errors.Wrap(err, "failed to take pending purchase")
	}
	if !ok {
		return nil, nil
	}
	var buy PendingBuy
	if err := json.Unmarshal(raw, &buy); err != nil {
		return nil, errors.Wrap(err, "failed to decode pending purchase")
	}
	return &buy, nil
}
