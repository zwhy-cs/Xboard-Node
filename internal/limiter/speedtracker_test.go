package limiter

import (
	"testing"

	"github.com/cedar2025/xboard-node/internal/model"
)

func TestSpeedTracker_UpdateUsers(t *testing.T) {
	st := NewSpeedTracker()

	users := []model.UserSpec{
		{ID: 1, UUID: "u1", SpeedLimit: 3},  // 3 Mbps
		{ID: 2, UUID: "u2", SpeedLimit: 0},  // unlimited
		{ID: 3, UUID: "u3", SpeedLimit: 10}, // 10 Mbps
	}
	st.UpdateUsers(users)

	b1 := st.GetLimiter("u1")
	if b1 == nil {
		t.Fatal("expected bucket for user 1")
	}
	expectedRate := float64(3 * 1000000 / 8)
	if float64(b1.Limit()) != expectedRate {
		t.Errorf("user 1 rate: got %v, want %v", float64(b1.Limit()), expectedRate)
	}
	if b1.Burst() != 3*1000000/8 {
		t.Errorf("user 1 burst: got %v, want %v", b1.Burst(), 3*1000000/8)
	}
	if st.GetLimiter("u2") != nil {
		t.Fatal("expected no bucket for unlimited user 2")
	}
	b3 := st.GetLimiter("u3")
	if b3 == nil || float64(b3.Limit()) != float64(10*1000000/8) {
		t.Fatalf("unexpected bucket for user 3: %v", b3)
	}
}

func TestSpeedTracker_PreservesExistingAndRemovesUsers(t *testing.T) {
	st := NewSpeedTracker()

	st.UpdateUsers([]model.UserSpec{
		{ID: 1, UUID: "u1", SpeedLimit: 3},
		{ID: 2, UUID: "u2", SpeedLimit: 5},
	})
	b1 := st.GetLimiter("u1")
	if b1 == nil || st.GetLimiter("u2") == nil {
		t.Fatal("expected buckets for both users")
	}

	st.UpdateUsers([]model.UserSpec{
		{ID: 1, UUID: "u1", SpeedLimit: 5},
	})
	b1After := st.GetLimiter("u1")
	if b1After != b1 {
		t.Error("expected same rate.Limiter instance to be reused")
	}
	if float64(b1After.Limit()) != float64(5*1000000/8) {
		t.Errorf("updated rate: got %v, want %v", float64(b1After.Limit()), float64(5*1000000/8))
	}
	if st.GetLimiter("u2") != nil {
		t.Error("expected removed user 2 bucket to be cleared")
	}
}
