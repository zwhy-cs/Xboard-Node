package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/cedar2025/xboard-node/internal/model"
	"golang.org/x/time/rate"
)

// Kernel is the interface for the embedded xray-core backend.
type Kernel interface {
	Start(nodeConfig *model.NodeSpec, users []model.UserSpec) error
	Stop()
	IsRunning() bool
	Reload(nodeConfig *model.NodeSpec, users []model.UserSpec) error

	AddUsers(users []model.UserSpec) (added int, err error)
	RemoveUsers(users []model.UserSpec) (removed int, err error)
	UpdateUsers(users []model.UserSpec) (added, removed int, err error)

	GetUserTraffic(ctx context.Context) (traffic map[int][2]int64, aliveIPs map[int]map[string]bool, connCount int, err error)
	CloseUserConnections(ctx context.Context, uuid string) error
	SetSpeedLimitFunc(fn func(uuid string) *rate.Limiter)
}

// ComputeHash returns a hash of config + user identities that would
// require a kernel restart/reconstruction if changed.
func ComputeHash(nc *model.NodeSpec, users []model.UserSpec) string {
	h := sha256.New()
	configData, _ := json.Marshal(nc)
	h.Write(configData)
	sorted := make([]model.UserSpec, len(users))
	copy(sorted, users)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for _, u := range sorted {
		fmt.Fprintf(h, "%d:%s,", u.ID, u.UUID)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// UserDiff computes which users to add and which to remove when transitioning
// from oldUsers to newUsers.
func UserDiff(oldUsers, newUsers []model.UserSpec) (toAdd, toRemove []model.UserSpec) {
	oldMap := make(map[int]model.UserSpec, len(oldUsers))
	for _, u := range oldUsers {
		oldMap[u.ID] = u
	}
	newMap := make(map[int]model.UserSpec, len(newUsers))
	for _, u := range newUsers {
		newMap[u.ID] = u
	}

	for _, u := range newUsers {
		old, exists := oldMap[u.ID]
		if !exists || old.UUID != u.UUID {
			toAdd = append(toAdd, u)
		}
	}
	for _, u := range oldUsers {
		next, exists := newMap[u.ID]
		if !exists || next.UUID != u.UUID {
			toRemove = append(toRemove, u)
		}
	}
	return
}
