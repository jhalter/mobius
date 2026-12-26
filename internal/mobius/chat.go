package mobius

import (
	"crypto/rand"
	"encoding/binary"
	"slices"
	"sync"

	"github.com/jhalter/hotline"
)

type PrivateChat struct {
	Subject    string
	ClientConn map[hotline.ClientID]*ClientConn

	joined []hotline.ClientID // the members in the order they joined
}

type ChatManager interface {
	New(cc *ClientConn) hotline.ChatID
	GetSubject(id hotline.ChatID) string
	Join(id hotline.ChatID, cc *ClientConn) bool // Reports false if there is no such chat
	Leave(id hotline.ChatID, clientID hotline.ClientID)
	// LeaveAll removes the client from every chat it is in, and returns the members left in each.
	LeaveAll(clientID hotline.ClientID) map[hotline.ChatID][]*ClientConn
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
	cm.chats[randID].joined = []hotline.ClientID{cc.ID}

	return randID
}

// Join adds cc to the chat. It reports false if the chat does not exist, which includes one that
// closed when its last member left.
func (cm *MemChatManager) Join(id hotline.ChatID, cc *ClientConn) bool {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	chat, ok := cm.chats[id]
	if !ok {
		return false
	}
	if _, member := chat.ClientConn[cc.ID]; !member {
		chat.joined = append(chat.joined, cc.ID)
	}
	chat.ClientConn[cc.ID] = cc
	return true
}

// Leave removes the client from the chat, and closes the chat if that was its last member.
func (cm *MemChatManager) Leave(id hotline.ChatID, clientID hotline.ClientID) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	cm.leaveLocked(id, clientID)
}

// LeaveAll removes a client that has disconnected from every chat it was in. It returns the
// members left in each of them, for telling them of it. A chat that closed is not included.
func (cm *MemChatManager) LeaveAll(clientID hotline.ClientID) map[hotline.ChatID][]*ClientConn {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	left := make(map[hotline.ChatID][]*ClientConn)
	for id, chat := range cm.chats {
		if _, ok := chat.ClientConn[clientID]; !ok {
			continue
		}
		cm.leaveLocked(id, clientID)
		if len(chat.ClientConn) > 0 {
			left[id] = chat.members()
		}
	}
	return left
}

// members returns the chat's members in the order they joined, as the original servers list
// them. Members whose joining was not recorded follow, by user ID.
func (chat *PrivateChat) members() []*ClientConn {
	members := make([]*ClientConn, 0, len(chat.ClientConn))
	listed := make(map[hotline.ClientID]bool, len(chat.joined))
	for _, id := range chat.joined {
		if cc, ok := chat.ClientConn[id]; ok && !listed[id] {
			members = append(members, cc)
			listed[id] = true
		}
	}
	var rest []*ClientConn
	for id, cc := range chat.ClientConn {
		if !listed[id] {
			rest = append(rest, cc)
		}
	}
	slices.SortFunc(rest, clientConnSortFunc)
	return append(members, rest...)
}

func (cm *MemChatManager) leaveLocked(id hotline.ChatID, clientID hotline.ClientID) {
	chat, ok := cm.chats[id]
	if !ok {
		return
	}

	delete(chat.ClientConn, clientID)
	chat.joined = slices.DeleteFunc(chat.joined, func(id hotline.ClientID) bool { return id == clientID })
	if len(chat.ClientConn) == 0 {
		delete(cm.chats, id)
	}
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

	return chat.members()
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
