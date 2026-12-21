package mobius

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/jhalter/go-hotline"
)

type ClientManager interface {
	List() []*ClientConn // Returns list of sorted clients
	Get(id hotline.ClientID) *ClientConn
	Add(cc *ClientConn)
	Delete(id hotline.ClientID)
}

type MemClientMgr struct {
	clients map[hotline.ClientID]*ClientConn

	mu           sync.Mutex
	nextClientID atomic.Uint32
}

func NewMemClientMgr() *MemClientMgr {
	return &MemClientMgr{
		clients: make(map[hotline.ClientID]*ClientConn),
	}
}

// List returns slice of sorted clients.
func (cm *MemClientMgr) List() []*ClientConn {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	var clients []*ClientConn
	for _, client := range cm.clients {
		clients = append(clients, client)
	}

	slices.SortFunc(clients, func(a, b *ClientConn) int {
		return cmp.Compare(
			uint16(a.ID),
			uint16(b.ID),
		)
	})

	return clients
}

func (cm *MemClientMgr) Get(id hotline.ClientID) *ClientConn {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	return cm.clients[id]
}

func (cm *MemClientMgr) Add(cc *ClientConn) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	// IDs are 16 bits, so the counter wraps after 65,535 logins. Skip 0 and any ID still held
	// by a connected client: replacing that entry would route the client's transactions to the
	// newcomer. If every ID is in use the last candidate is reused; the process runs out of
	// file descriptors long before that.
	for range 1 << 16 {
		id := uint16(cm.nextClientID.Add(1))
		if id == 0 {
			continue
		}
		cc.ID = hotline.ClientID(id)
		if _, inUse := cm.clients[cc.ID]; !inUse {
			break
		}
	}

	cm.clients[cc.ID] = cc
}

func (cm *MemClientMgr) Delete(id hotline.ClientID) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	delete(cm.clients, id)
}
