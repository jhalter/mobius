package mobius

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisBanMgr implements the BanMgr interface using Redis as the backend
type RedisBanMgr struct {
	client *redis.Client
	logger *slog.Logger
}

// NewRedisBanMgr indexes existing username bans once, before accepting logins.
func NewRedisBanMgr(client *redis.Client, logger *slog.Logger) (*RedisBanMgr, error) {
	ctx := context.Background()
	names, err := client.SMembers(ctx, RedisKeyBannedUsers).Result()
	if err != nil {
		return nil, err
	}
	if len(names) > 0 {
		// Keep the first spelling in byte order, as for duplicate YAML entries.
		slices.Sort(names)
		args := make([]any, 0, len(names)*2)
		for _, name := range names {
			args = append(args, name, loginKey(name))
		}
		// Only move names still present. Another server may have already
		// migrated and unbanned one since SMEMBERS.
		const migrate = `for i = 1, #ARGV, 2 do
			if redis.call('SISMEMBER', KEYS[1], ARGV[i]) == 1 then
				redis.call('HSETNX', KEYS[2], ARGV[i+1], ARGV[i])
				redis.call('SREM', KEYS[1], ARGV[i])
			end
		end
		return 1`
		if err := client.Eval(ctx, migrate, []string{RedisKeyBannedUsers, RedisKeyBannedLogins}, args...).Err(); err != nil {
			return nil, err
		}
	}
	return &RedisBanMgr{client: client, logger: logger}, nil
}

// Add adds an IP ban (maintains compatibility with existing interface)
func (r *RedisBanMgr) Add(ip string, until *time.Time) error {
	ctx := context.Background()

	if until == nil {
		// Permanent ban - add to the permanent ban set
		return r.client.SAdd(ctx, RedisKeyBannedIPs, ip).Err()
	}

	// Temporary ban - use a separate key with expiration
	tempKey := RedisKeyTempBannedIPs + ip
	duration := time.Until(*until)
	if duration <= 0 {
		// Already expired, don't add the ban
		return nil
	}

	return r.client.Set(ctx, tempKey, "1", duration).Err()
}

// IsBanned checks if an IP is banned (maintains compatibility with existing interface)
// On Redis errors, logs the error and returns true (fail-safe: deny access)
func (r *RedisBanMgr) IsBanned(ip string) (bool, *time.Time) {
	ctx := context.Background()

	// Check permanent ban first
	banned, err := r.client.SIsMember(ctx, RedisKeyBannedIPs, ip).Result()
	if err != nil {
		r.logger.Error("Redis error checking IP ban, denying access (fail-safe)", "ip", ip, "err", err)
		return true, nil // Fail-safe: deny access on error
	}
	if banned {
		return true, nil // Permanent ban
	}

	// Check temporary ban
	tempKey := RedisKeyTempBannedIPs + ip
	exists, err := r.client.Exists(ctx, tempKey).Result()
	if err != nil {
		r.logger.Error("Redis error checking temp IP ban, denying access (fail-safe)", "ip", ip, "err", err)
		return true, nil // Fail-safe: deny access on error
	}
	if exists > 0 {
		// Get TTL to calculate expiration time
		ttl, err := r.client.TTL(ctx, tempKey).Result()
		if err != nil {
			r.logger.Error("Redis error getting TTL for temp ban, denying access (fail-safe)", "ip", ip, "err", err)
			return true, nil // Fail-safe: deny access on error
		}
		if ttl > 0 {
			expiration := time.Now().Add(ttl)
			return true, &expiration
		}
	}

	return false, nil
}

// UnbanIP removes an IP from both permanent and temporary ban lists
func (r *RedisBanMgr) UnbanIP(ip string) error {
	ctx := context.Background()

	pipe := r.client.Pipeline()
	pipe.SRem(ctx, RedisKeyBannedIPs, ip)
	pipe.Del(ctx, RedisKeyTempBannedIPs+ip)

	_, err := pipe.Exec(ctx)
	return err
}

// BanUsername keeps the original spelling for display.
func (r *RedisBanMgr) BanUsername(username string) error {
	return r.client.HSetNX(context.Background(), RedisKeyBannedLogins, loginKey(username), username).Err()
}

func (r *RedisBanMgr) UnbanUsername(username string) error {
	return r.client.HDel(context.Background(), RedisKeyBannedLogins, loginKey(username)).Err()
}

// IsUsernameBanned denies access if Redis cannot check the ban.
func (r *RedisBanMgr) IsUsernameBanned(username string) bool {
	banned, err := r.client.HExists(context.Background(), RedisKeyBannedLogins, loginKey(username)).Result()
	if err != nil {
		r.logger.Error("Redis error checking username ban, denying access (fail-safe)", "username", username, "err", err)
		return true
	}
	return banned
}

// BanNickname adds a nickname to the banned nicknames set
func (r *RedisBanMgr) BanNickname(nickname string) error {
	ctx := context.Background()
	return r.client.SAdd(ctx, RedisKeyBannedNicknames, nickname).Err()
}

// UnbanNickname removes a nickname from the banned nicknames set
func (r *RedisBanMgr) UnbanNickname(nickname string) error {
	ctx := context.Background()
	return r.client.SRem(ctx, RedisKeyBannedNicknames, nickname).Err()
}

// IsNicknameBanned checks if a nickname is banned
// On Redis errors, logs the error and returns true (fail-safe: deny access)
func (r *RedisBanMgr) IsNicknameBanned(nickname string) bool {
	ctx := context.Background()
	banned, err := r.client.SIsMember(ctx, RedisKeyBannedNicknames, nickname).Result()
	if err != nil {
		r.logger.Error("Redis error checking nickname ban, denying access (fail-safe)", "nickname", nickname, "err", err)
		return true // Fail-safe: deny access on error
	}
	return banned
}

// ListBannedIPs returns all banned IP addresses (both permanent and temporary)
func (r *RedisBanMgr) ListBannedIPs() ([]string, error) {
	ctx := context.Background()

	// Get permanent bans
	permanentIPs, err := r.client.SMembers(ctx, RedisKeyBannedIPs).Result()
	if err != nil {
		return nil, err
	}

	// Get temporary bans by scanning for temp ban keys (non-blocking unlike Keys())
	var tempIPs []string
	var cursor uint64
	for {
		var keys []string
		keys, cursor, err = r.client.Scan(ctx, cursor, RedisKeyTempBannedIPs+"*", 100).Result()
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			ip := strings.TrimPrefix(key, RedisKeyTempBannedIPs)
			tempIPs = append(tempIPs, ip)
		}
		if cursor == 0 {
			break
		}
	}

	// Combine and deduplicate
	allIPs := append(permanentIPs, tempIPs...)
	seen := make(map[string]bool)
	var uniqueIPs []string
	for _, ip := range allIPs {
		if !seen[ip] {
			seen[ip] = true
			uniqueIPs = append(uniqueIPs, ip)
		}
	}

	return uniqueIPs, nil
}

// ListBannedUsernames returns all banned usernames
func (r *RedisBanMgr) ListBannedUsernames() ([]string, error) {
	ctx := context.Background()
	return r.client.HVals(ctx, RedisKeyBannedLogins).Result()
}

// ListBannedNicknames returns all banned nicknames
func (r *RedisBanMgr) ListBannedNicknames() ([]string, error) {
	ctx := context.Background()
	return r.client.SMembers(ctx, RedisKeyBannedNicknames).Result()
}

// Ensure RedisBanMgr implements the BanMgr interface
var _ BanMgr = (*RedisBanMgr)(nil)
