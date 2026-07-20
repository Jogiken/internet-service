package allocator

import (
	"testing"

	"jogiken.com/internet/pba-manager/internal/config"
)

func TestDetermineN(t *testing.T) {
	tiers := []config.Tier{
		{FreeRatioMin: 0.75, BlockSize: 4096},
		{FreeRatioMin: 0.50, BlockSize: 2048},
		{FreeRatioMin: 0.25, BlockSize: 1024},
		{FreeRatioMin: 0.00, BlockSize: 512},
	}
	minSlot := 512

	cases := []struct {
		ratio float64
		wantN int
	}{
		{1.00, 8},
		{0.75, 8},
		{0.74, 4},
		{0.50, 4},
		{0.49, 2},
		{0.25, 2},
		{0.24, 1},
		{0.00, 1},
	}
	for _, tc := range cases {
		got := DetermineN(tc.ratio, tiers, minSlot)
		if got != tc.wantN {
			t.Errorf("DetermineN(%.2f) = %d, want %d", tc.ratio, got, tc.wantN)
		}
	}
}

func TestSlotStarts(t *testing.T) {
	starts := SlotStarts(1024, 65535, 512)
	// (65535-1024+1)/512 = 126 slots; last start = 1024 + 125*512 = 65024
	if len(starts) != 126 {
		t.Errorf("expected 126 slots, got %d", len(starts))
	}
	if starts[0] != 1024 {
		t.Errorf("first slot should be 1024, got %d", starts[0])
	}
	if starts[len(starts)-1] != 65024 {
		t.Errorf("last slot should be 65024, got %d", starts[len(starts)-1])
	}
}

func TestTotalSlots(t *testing.T) {
	ips := []string{"1.2.3.4", "1.2.3.5"}
	got := TotalSlots(ips, 1024, 65535, 512)
	// 126 per IP * 2 IPs = 252
	if got != 252 {
		t.Errorf("TotalSlots = %d, want 252", got)
	}
}
