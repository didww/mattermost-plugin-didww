// Package kvstoretest provides an in-memory KVStore for unit tests.
package kvstoretest

import (
	"context"
	"errors"
	"maps"
	"sync"

	"github.com/didww/mattermost-plugin-didww/server/store/kvstore"
)

// Mem is an in-memory kvstore.KVStore. Expiry isn't modelled.
type Mem struct {
	mu       sync.Mutex
	Mappings map[string]string
	Convs    map[string]*kvstore.Conversation
	Roots    map[string]*kvstore.Conversation
	SeenSMS  map[string]bool
	Calls    map[string]*kvstore.Call
	Buys     map[string]*kvstore.PendingBuy
	Offers   map[string]map[string]kvstore.Offer
	// FailSaveCall makes SaveCall fail.
	FailSaveCall bool
	// FailSaveConversation makes SaveConversation fail: "all" before anything is saved,
	// "root" after the record by number is saved but before the record by thread root is.
	FailSaveConversation string

	locksMu sync.Mutex
	locks   map[string]chan struct{}
}

var _ kvstore.KVStore = (*Mem)(nil)

func New() *Mem {
	return &Mem{
		Mappings: map[string]string{},
		Convs:    map[string]*kvstore.Conversation{},
		Roots:    map[string]*kvstore.Conversation{},
		SeenSMS:  map[string]bool{},
		Calls:    map[string]*kvstore.Call{},
		Buys:     map[string]*kvstore.PendingBuy{},
		Offers:   map[string]map[string]kvstore.Offer{},
	}
}

func (m *Mem) GetChannelForNumber(number string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Mappings[number], nil
}

func (m *Mem) SetChannelForNumber(number, channelID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Mappings[number] = channelID
	return nil
}

func (m *Mem) DeleteChannelForNumber(number string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Mappings, number)
	return nil
}

func (m *Mem) ListMappings() (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	maps.Copy(out, m.Mappings)
	return out, nil
}

func (m *Mem) GetConversation(did, remote string) (*kvstore.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyConv(m.Convs[did+"_"+remote]), nil
}

func (m *Mem) GetConversationByRoot(rootID string) (*kvstore.Conversation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyConv(m.Roots[rootID]), nil
}

func (m *Mem) SaveConversation(conv *kvstore.Conversation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailSaveConversation == "all" {
		return errors.New("save failed")
	}
	m.Convs[conv.DID+"_"+conv.Remote] = copyConv(conv)
	if m.FailSaveConversation == "root" {
		return errors.New("save failed")
	}
	m.Roots[conv.RootID] = copyConv(conv)
	return nil
}

func copyConv(c *kvstore.Conversation) *kvstore.Conversation {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

func (m *Mem) MarkSMSSeen(smsID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SeenSMS[smsID] {
		return false, nil
	}
	m.SeenSMS[smsID] = true
	return true, nil
}

func (m *Mem) ForgetSMS(smsID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.SeenSMS, smsID)
	return nil
}

func (m *Mem) GetCall(callID string) (*kvstore.Call, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.Calls[callID]; c != nil {
		cp := *c
		return &cp, nil
	}
	return nil, nil
}

func (m *Mem) SaveCall(callID string, call *kvstore.Call) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailSaveCall {
		return errors.New("save failed")
	}
	cp := *call
	m.Calls[callID] = &cp
	return nil
}

func (m *Mem) SaveOffers(userID string, offers map[string]kvstore.Offer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Offers[userID] = maps.Clone(offers)
	return nil
}

func (m *Mem) GetOffer(userID, skuID string) (*kvstore.Offer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if offer, ok := m.Offers[userID][skuID]; ok {
		return &offer, nil
	}
	return nil, nil
}

func (m *Mem) SavePendingBuy(token string, buy *kvstore.PendingBuy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *buy
	m.Buys[token] = &cp
	return nil
}

func (m *Mem) TakePendingBuy(token string) (*kvstore.PendingBuy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	buy := m.Buys[token]
	delete(m.Buys, token)
	return buy, nil
}

// LockConversation locks per did and remote within the process, like the cluster lock does
// across nodes.
func (m *Mem) LockConversation(ctx context.Context, did, remote string) (func(), error) {
	key := did + "_" + remote
	for {
		m.locksMu.Lock()
		if m.locks == nil {
			m.locks = map[string]chan struct{}{}
		}
		held, busy := m.locks[key]
		if !busy {
			done := make(chan struct{})
			m.locks[key] = done
			m.locksMu.Unlock()
			return func() {
				m.locksMu.Lock()
				delete(m.locks, key)
				m.locksMu.Unlock()
				close(done)
			}, nil
		}
		m.locksMu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
