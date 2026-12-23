package mobius

import (
	"fmt"
	"os"
	"path"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type BanFile struct {
	banList     map[string]*time.Time
	bannedUsers map[string]bool
	bannedNicks map[string]bool
	filePath    string

	sync.Mutex
}

func NewBanFile(path string) (*BanFile, error) {
	bf := &BanFile{
		filePath:    path,
		banList:     make(map[string]*time.Time),
		bannedUsers: make(map[string]bool),
		bannedNicks: make(map[string]bool),
	}

	err := bf.Reload()
	if err != nil {
		return nil, fmt.Errorf("load ban file: %w", err)
	}

	return bf, nil
}

type BanFileData struct {
	BanList     map[string]*time.Time `yaml:"banList"`
	BannedUsers map[string]bool       `yaml:"bannedUsers"`
	BannedNicks map[string]bool       `yaml:"bannedNicks"`
}

func (bf *BanFile) Reload() error {
	bf.Lock()
	defer bf.Unlock()

	// Decode into fresh maps. A failed reload must never lift active bans.
	content, err := os.ReadFile(bf.filePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read ban file: %w", err)
	}
	var data BanFileData
	if len(content) > 0 {
		if err := yaml.Unmarshal(content, &data); err != nil ||
			(data.BanList == nil && data.BannedUsers == nil && data.BannedNicks == nil) {
			// Legacy files are a plain address-to-expiry map.
			data = BanFileData{}
			if err := yaml.Unmarshal(content, &data.BanList); err != nil {
				return fmt.Errorf("decode yaml: %w", err)
			}
		}
	}
	if data.BanList == nil {
		data.BanList = make(map[string]*time.Time)
	}
	if data.BannedUsers == nil {
		data.BannedUsers = make(map[string]bool)
	}
	if data.BannedNicks == nil {
		data.BannedNicks = make(map[string]bool)
	}
	bf.banList, bf.bannedUsers, bf.bannedNicks = data.BanList, data.BannedUsers, data.BannedNicks
	return nil
}

// add is the internal implementation that assumes the caller holds the lock.
func (bf *BanFile) add(ip string, until *time.Time) error {
	old, existed := bf.banList[ip]
	bf.banList[ip] = until

	if err := bf.save(); err != nil {
		if existed {
			bf.banList[ip] = old
		} else {
			delete(bf.banList, ip)
		}
		return err
	}

	return nil
}

func (bf *BanFile) Add(ip string, until *time.Time) error {
	bf.Lock()
	defer bf.Unlock()

	return bf.add(ip, until)
}

// save persists the ban data to disk.
// Caller must hold bf.Lock().
func (bf *BanFile) save() error {
	data := BanFileData{
		BanList:     bf.banList,
		BannedUsers: bf.bannedUsers,
		BannedNicks: bf.bannedNicks,
	}

	out, err := yaml.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal yaml: %v", err)
	}

	err = os.WriteFile(path.Join(bf.filePath), out, 0644)
	if err != nil {
		return fmt.Errorf("write file: %v", err)
	}

	return nil
}

func (bf *BanFile) IsBanned(ip string) (bool, *time.Time) {
	bf.Lock()
	defer bf.Unlock()

	if until, ok := bf.banList[ip]; ok {
		return true, until
	}

	return false, nil
}

// UnbanIP removes an IP from the banned IPs list
func (bf *BanFile) UnbanIP(ip string) error {
	bf.Lock()
	defer bf.Unlock()

	old, existed := bf.banList[ip]
	delete(bf.banList, ip)

	if err := bf.save(); err != nil {
		if existed {
			bf.banList[ip] = old
		}
		return err
	}

	return nil
}

// BanUsername adds a username to the banned users set
func (bf *BanFile) BanUsername(username string) error {
	bf.Lock()
	defer bf.Unlock()

	old, existed := bf.bannedUsers[username]
	bf.bannedUsers[username] = true

	if err := bf.save(); err != nil {
		if existed {
			bf.bannedUsers[username] = old
		} else {
			delete(bf.bannedUsers, username)
		}
		return err
	}

	return nil
}

// UnbanUsername removes a username from the banned users set
func (bf *BanFile) UnbanUsername(username string) error {
	bf.Lock()
	defer bf.Unlock()

	old, existed := bf.bannedUsers[username]
	delete(bf.bannedUsers, username)

	if err := bf.save(); err != nil {
		if existed {
			bf.bannedUsers[username] = old
		}
		return err
	}

	return nil
}

// IsUsernameBanned checks if a username is banned
func (bf *BanFile) IsUsernameBanned(username string) bool {
	bf.Lock()
	defer bf.Unlock()

	return bf.bannedUsers[username]
}

// BanNickname adds a nickname to the banned nicknames set
func (bf *BanFile) BanNickname(nickname string) error {
	bf.Lock()
	defer bf.Unlock()

	old, existed := bf.bannedNicks[nickname]
	bf.bannedNicks[nickname] = true

	if err := bf.save(); err != nil {
		if existed {
			bf.bannedNicks[nickname] = old
		} else {
			delete(bf.bannedNicks, nickname)
		}
		return err
	}

	return nil
}

// UnbanNickname removes a nickname from the banned nicknames set
func (bf *BanFile) UnbanNickname(nickname string) error {
	bf.Lock()
	defer bf.Unlock()

	old, existed := bf.bannedNicks[nickname]
	delete(bf.bannedNicks, nickname)

	if err := bf.save(); err != nil {
		if existed {
			bf.bannedNicks[nickname] = old
		}
		return err
	}

	return nil
}

// IsNicknameBanned checks if a nickname is banned
func (bf *BanFile) IsNicknameBanned(nickname string) bool {
	bf.Lock()
	defer bf.Unlock()

	return bf.bannedNicks[nickname]
}

// ListBannedIPs returns all banned IP addresses
func (bf *BanFile) ListBannedIPs() ([]string, error) {
	bf.Lock()
	defer bf.Unlock()

	var ips []string
	for ip := range bf.banList {
		ips = append(ips, ip)
	}
	return ips, nil
}

// ListBannedUsernames returns all banned usernames
func (bf *BanFile) ListBannedUsernames() ([]string, error) {
	bf.Lock()
	defer bf.Unlock()

	var usernames []string
	for username := range bf.bannedUsers {
		usernames = append(usernames, username)
	}
	return usernames, nil
}

// ListBannedNicknames returns all banned nicknames
func (bf *BanFile) ListBannedNicknames() ([]string, error) {
	bf.Lock()
	defer bf.Unlock()

	var nicknames []string
	for nickname := range bf.bannedNicks {
		nicknames = append(nicknames, nickname)
	}
	return nicknames, nil
}

// Ensure BanFile implements the BanMgr interface
var _ BanMgr = (*BanFile)(nil)

// BanDuration is the length of time for temporary bans.
const BanDuration = 30 * time.Minute

// Redis key constants for ban management
const (
	RedisKeyBannedIPs       = "mobius:banned:ips"
	RedisKeyBannedUsers     = "mobius:banned:users"
	RedisKeyBannedNicknames = "mobius:banned:nicknames"
	RedisKeyTempBannedIPs   = "mobius:temp_banned:ips:"
)

type BanMgr interface {
	Add(ip string, until *time.Time) error
	IsBanned(ip string) (bool, *time.Time)

	// IP banning
	UnbanIP(ip string) error

	// Username banning
	BanUsername(username string) error
	UnbanUsername(username string) error
	IsUsernameBanned(username string) bool

	// Nickname banning
	BanNickname(nickname string) error
	UnbanNickname(nickname string) error
	IsNicknameBanned(nickname string) bool

	// List operations
	ListBannedIPs() ([]string, error)
	ListBannedUsernames() ([]string, error)
	ListBannedNicknames() ([]string, error)
}
