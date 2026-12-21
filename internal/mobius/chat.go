package mobius

import (
	"crypto/rand"
	"encoding/binary"
	"slices"
	"sync"

	"github.com/jhalter/go-hotline"
)

type PrivateChat struct {
	Subject    string
	ClientConn map[hotline.ClientID]*ClientConn
}

type ChatManager interface {
	New(cc *ClientConn) hotline.ChatID
	GetSubject(id hotline.ChatID) string
	Join(id hotline.ChatID, cc *ClientConn)
	Leave(id hotline.ChatID, clientID hotline.ClientID)
	SetSubject(id hotline.ChatID, subject string)
	Members(id hotline.ChatID) []*ClientConn
}

type MemChatManager struct {
	chats map[hotline.ChatID]*PrivateChat

	mu sync.Mutex
}

func NewMemChatManager() *MemChatManager {
	return &MemChatManager{
		chats: make(map[hotline.ChatID]*PrivateChat),
	}
}

func (cm *MemChatManager) New(cc *ClientConn) hotline.ChatID {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	var b [4]byte
	_, _ = rand.Read(b[:])
	randID := hotline.ChatID(binary.BigEndian.Uint32(b[:]))

	cm.chats[randID] = &PrivateChat{ClientConn: make(map[hotline.ClientID]*ClientConn)}

	cm.chats[randID].ClientConn[cc.ID] = cc

	return randID
}

func (cm *MemChatManager) Join(id hotline.ChatID, cc *ClientConn) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	// Chat IDs come from clients; an unknown ID is ignored rather than dereferenced.
	chat, ok := cm.chats[id]
	if !ok {
		return
	}
	chat.ClientConn[cc.ID] = cc
}

func (cm *MemChatManager) Leave(id hotline.ChatID, clientID hotline.ClientID) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	privChat, ok := cm.chats[id]
	if !ok {
		return
	}

	delete(privChat.ClientConn, clientID)
}

func (cm *MemChatManager) GetSubject(id hotline.ChatID) string {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	chat, ok := cm.chats[id]
	if !ok {
		return ""
	}
	return chat.Subject
}

func (cm *MemChatManager) Members(id hotline.ChatID) []*ClientConn {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	chat, ok := cm.chats[id]
	if !ok {
		return nil
	}

	var members []*ClientConn
	for _, cc := range chat.ClientConn {
		members = append(members, cc)
	}

	slices.SortFunc(members, clientConnSortFunc)

	return members
}

func (cm *MemChatManager) SetSubject(id hotline.ChatID, subject string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	chat, ok := cm.chats[id]
	if !ok {
		return
	}

	chat.Subject = subject
}
