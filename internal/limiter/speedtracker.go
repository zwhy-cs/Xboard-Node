package limiter

import (
	"sync"
	"sync/atomic"

	"github.com/cedar2025/xboard-node/internal/model"
	"golang.org/x/time/rate"
)

// SpeedTracker manages per-user token-bucket rate limiters keyed by user ID
// and looked up by user UUID.
type SpeedTracker struct {
	mu      sync.RWMutex
	users   map[int]model.UserSpec
	buckets map[int]*rate.Limiter // userID → shared rate limiter
	uuidMap map[string]int        // UUID → userID

	hasLimits atomic.Bool
}

func NewSpeedTracker() *SpeedTracker {
	return &SpeedTracker{
		users:   make(map[int]model.UserSpec),
		buckets: make(map[int]*rate.Limiter),
		uuidMap: make(map[string]int),
	}
}

// UpdateUsers refreshes the user speed-limit table, updates existing buckets,
// and cleans up buckets for removed or now-unlimited users.
func (t *SpeedTracker) UpdateUsers(users []model.UserSpec) {
	t.mu.Lock()
	defer t.mu.Unlock()

	newUsers := make(map[int]model.UserSpec, len(users))
	newUUIDMap := make(map[string]int, len(users))

	for _, user := range users {
		newUsers[user.ID] = user
		if user.UUID != "" {
			newUUIDMap[user.UUID] = user.ID
		}
		if lim, ok := t.buckets[user.ID]; ok {
			if user.SpeedLimit > 0 {
				bps, burst := speedToRate(user.SpeedLimit)
				lim.SetLimit(rate.Limit(bps))
				lim.SetBurst(burst)
			} else {
				delete(t.buckets, user.ID)
			}
		}
	}

	for id := range t.buckets {
		if _, ok := newUsers[id]; !ok {
			delete(t.buckets, id)
		}
	}

	t.users = newUsers
	t.uuidMap = newUUIDMap
	t.hasLimits.Store(len(t.buckets) > 0)
}

// GetLimiter returns the rate limiter for the given user UUID, or nil if unlimited.
func (t *SpeedTracker) GetLimiter(uuid string) *rate.Limiter {
	t.mu.RLock()
	uid, exists := t.uuidMap[uuid]
	if !exists {
		t.mu.RUnlock()
		return nil
	}
	if lim, ok := t.buckets[uid]; ok {
		t.mu.RUnlock()
		return lim
	}
	u, userExists := t.users[uid]
	t.mu.RUnlock()

	if !userExists || u.SpeedLimit <= 0 {
		return nil
	}

	bps, burst := speedToRate(u.SpeedLimit)
	lim := rate.NewLimiter(rate.Limit(bps), burst)

	t.mu.Lock()
	if existing, ok := t.buckets[uid]; ok {
		t.mu.Unlock()
		return existing
	}
	t.buckets[uid] = lim
	t.hasLimits.Store(true)
	t.mu.Unlock()
	return lim
}

func (t *SpeedTracker) HasLimits() bool {
	return t.hasLimits.Load()
}

func (t *SpeedTracker) LimitedUserCount() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.buckets)
}

func speedToRate(mbps int) (bytesPerSec int, burst int) {
	bytesPerSec = mbps * 1_000_000 / 8
	burst = bytesPerSec
	if burst < 64*1024 {
		burst = 64 * 1024
	}
	return bytesPerSec, burst
}
