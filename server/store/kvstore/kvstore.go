// Package kvstore wraps the plugin's KV records so the rest of the plugin never builds keys or
// decodes values itself.
package kvstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/mattermost/mattermost/server/public/pluginapi"
	"github.com/mattermost/mattermost/server/public/pluginapi/cluster"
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

// Offer is what an admin was shown about a SKU by /didww coverage, kept so that /didww buy
// can say what is being bought and for how much.
type Offer struct {
	AreaName         string `json:"area_name"`
	Prefix           string `json:"prefix"`
	SetupPrice       string `json:"setup_price"`
	MonthlyPrice     string `json:"monthly_price"`
	ChannelsIncluded int    `json:"channels_included"`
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
	// LockConversation holds a cluster-wide lock on the conversation between did and remote,
	// so two nodes can't both start a thread for it. Call the returned func to release it.
	LockConversation(ctx context.Context, did, remote string) (unlock func(), err error)

	// MarkSMSSeen records an inbound SMS ID and reports whether it was new. DIDWW retries
	// deliveries for an hour, so IDs are kept for two.
	MarkSMSSeen(smsID string) (bool, error)
	// ForgetSMS removes the mark, so a delivery that failed to post is processed when DIDWW retries it.
	ForgetSMS(smsID string) error

	GetCall(callID string) (*Call, error)
	SaveCall(callID string, call *Call) error

	// SaveOffers replaces the SKUs userID was last shown, keyed by SKU ID. They expire after an hour.
	SaveOffers(userID string, offers map[string]Offer) error
	// GetOffer returns a SKU userID was shown, or nil.
	GetOffer(userID, skuID string) (*Offer, error)

	SavePendingBuy(token string, buy *PendingBuy) error
	// TakePendingBuy returns and deletes a pending purchase, or nil if it expired or was
	// already taken. Only one caller can take a given token.
	TakePendingBuy(token string) (*PendingBuy, error)
}

// Keys are capped at 150 bytes, so prefixes stay short and long IDs are hashed.
const (
	// mappingsKey holds every DID -> channel mapping in one record, so listing them is one
	// read however many other keys the plugin has.
	mappingsKey = "mappings"
	// mappingPrefix keyed one record per DID before mappingsKey; read only to migrate.
	mappingPrefix   = "map_"
	lockPrefix      = "lock_conv_"
	mappingsLockKey = "lock_mappings"
	lockTimeout     = 10 * time.Second
	convPrefix      = "conv_"
	rootPrefix      = "root_"
	smsPrefix       = "sms_"
	callPrefix      = "call_"
	buyPrefix       = "buy_"
	offersPrefix    = "offers_"

	smsSeenTTL    = 2 * time.Hour
	callTTL       = 24 * time.Hour
	pendingBuyTTL = 15 * time.Minute
	offersTTL     = time.Hour
	// listPageSize is the page size when scanning all keys, which only the migration does.
	listPageSize = 1000
)

type Client struct {
	client *pluginapi.Client
	api    cluster.MutexPluginAPI
}

// NewKVStore returns the plugin's KVStore. api is the raw plugin API, used for cluster locks.
func NewKVStore(client *pluginapi.Client, api cluster.MutexPluginAPI) KVStore {
	return Client{client: client, api: api}
}

func hashed(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func (kv Client) GetChannelForNumber(number string) (string, error) {
	mappings, err := kv.mappings()
	if err != nil {
		return "", err
	}
	return mappings[number], nil
}

func (kv Client) SetChannelForNumber(number, channelID string) error {
	return kv.updateMappings(func(m map[string]string) { m[number] = channelID })
}

func (kv Client) DeleteChannelForNumber(number string) error {
	return kv.updateMappings(func(m map[string]string) { delete(m, number) })
}

func (kv Client) ListMappings() (map[string]string, error) {
	return kv.mappings()
}

// mappings reads the mapping record, migrating the old per-DID records on first use.
func (kv Client) mappings() (map[string]string, error) {
	var m map[string]string
	if err := kv.client.KV.Get(mappingsKey, &m); err != nil {
		return nil, errors.Wrap(err, "failed to get number mappings")
	}
	if m != nil {
		return m, nil
	}
	if err := kv.migrateMappings(); err != nil {
		return nil, err
	}
	if err := kv.client.KV.Get(mappingsKey, &m); err != nil {
		return nil, errors.Wrap(err, "failed to get number mappings")
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}

func (kv Client) updateMappings(change func(map[string]string)) error {
	// Changes queue on a cluster lock; the atomic write alone gives up after a few
	// conflicts, which several admins mapping numbers at once could cause.
	ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
	defer cancel()
	unlock, err := kv.lock(ctx, mappingsLockKey)
	if err != nil {
		return err
	}
	defer unlock()

	// Make sure the record exists, so the update doesn't lose mappings that are yet to migrate.
	if _, err = kv.mappings(); err != nil {
		return err
	}
	err = kv.client.KV.SetAtomicWithRetries(mappingsKey, func(old []byte) (any, error) {
		m := map[string]string{}
		if len(old) > 0 {
			if decodeErr := json.Unmarshal(old, &m); decodeErr != nil {
				return nil, errors.Wrap(decodeErr, "failed to decode number mappings")
			}
		}
		change(m)
		return m, nil
	})
	return errors.Wrap(err, "failed to update number mappings")
}

// migrateMappings builds the mapping record from the per-DID records, scanning every key
// page by page. It only writes the record if none exists yet, so a node that loses the race
// keeps the winner's record, and the old records are left alone.
func (kv Client) migrateMappings() error {
	m := map[string]string{}
	for page := 0; ; page++ {
		keys, err := kv.client.KV.ListKeys(page, listPageSize)
		if err != nil {
			return errors.Wrap(err, "failed to list keys")
		}
		for _, key := range keys {
			number, ok := strings.CutPrefix(key, mappingPrefix)
			if !ok {
				continue
			}
			var channelID string
			if err := kv.client.KV.Get(key, &channelID); err != nil {
				return errors.Wrap(err, "failed to get number mapping")
			}
			if channelID != "" {
				m[number] = channelID
			}
		}
		if len(keys) < listPageSize {
			break
		}
	}
	if _, err := kv.client.KV.Set(mappingsKey, m, pluginapi.SetAtomic(nil)); err != nil {
		return errors.Wrap(err, "failed to save number mappings")
	}
	return nil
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

func (kv Client) LockConversation(ctx context.Context, did, remote string) (func(), error) {
	return kv.lock(ctx, lockPrefix+hashed(did+"_"+remote))
}

// lock takes a cluster-wide lock on key; call the returned func to release it.
func (kv Client) lock(ctx context.Context, key string) (func(), error) {
	mutex, err := cluster.NewMutex(kv.api, key)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create lock")
	}
	if err := mutex.LockWithContext(ctx); err != nil {
		return nil, errors.Wrap(err, "failed to take lock")
	}
	return mutex.Unlock, nil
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

func (kv Client) SaveOffers(userID string, offers map[string]Offer) error {
	_, err := kv.client.KV.Set(offersPrefix+userID, offers, pluginapi.SetExpiry(offersTTL))
	return errors.Wrap(err, "failed to save offers")
}

func (kv Client) GetOffer(userID, skuID string) (*Offer, error) {
	var offers map[string]Offer
	if err := kv.client.KV.Get(offersPrefix+userID, &offers); err != nil {
		return nil, errors.Wrap(err, "failed to get offers")
	}
	if offer, ok := offers[skuID]; ok {
		return &offer, nil
	}
	return nil, nil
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
