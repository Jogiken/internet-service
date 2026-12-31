package portblock

import (
	"fmt"
	"math"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"
)

var (
	now   = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	delay = 5 * time.Minute
	ip1   = netip.MustParseAddr("203.0.113.32")
	ip2   = netip.MustParseAddr("203.0.113.33")
)

// standard は設計どおりの設定。公開 IP 1 つに 126 スロットが取れる。
func standard() Config {
	return Config{
		Start: 1024, End: 65535, SlotSize: 512, ReuseDelay: delay,
		Tiers: []Tier{{0.75, 4096}, {0.50, 2048}, {0.25, 1024}, {0, 512}},
	}
}

// fixed は、空き率によらず size ポートを渡す設定。公開 IP 1 つに count スロットが取れる。
func fixed(size, count int) Config {
	return Config{
		Start: 1024, End: 1024 + 512*count - 1, SlotSize: 512, ReuseDelay: delay,
		Tiers: []Tier{{0, size}},
	}
}

// slotsFor は、一度も使われていないスロットを公開 IP、ポートの順に並べて返す。
func slotsFor(cfg Config, ips ...netip.Addr) []Slot {
	var out []Slot
	for _, ip := range ips {
		for p := cfg.Start; p+cfg.SlotSize-1 <= cfg.End; p += cfg.SlotSize {
			out = append(out, Slot{IP: ip, Start: p})
		}
	}
	return out
}

func publicIPs(n int) []netip.Addr {
	out := []netip.Addr{ip1}
	for len(out) < n {
		out = append(out, out[len(out)-1].Next())
	}
	return out
}

// release は、slots を username が ago 前に解放した状態にする。
func release(slots []Slot, username string, ago time.Duration) {
	for i := range slots {
		slots[i].LastUsername, slots[i].LastReleasedAt = username, now.Add(-ago)
	}
}

func expect(t *testing.T, p *Pool, username string, ip netip.Addr, start, size int) {
	t.Helper()
	got, ok := p.Allocate(username)
	if want := (Range{ip, start, start + size - 1}); !ok || got != want {
		t.Errorf("Allocate(%q) = %v, %v; want %v", username, got, ok, want)
	}
}

func expectNone(t *testing.T, p *Pool, username string) {
	t.Helper()
	if got, ok := p.Allocate(username); ok {
		t.Errorf("Allocate(%q) = %v; want exhausted", username, got)
	}
}

func TestSizeByFreeRatio(t *testing.T) {
	// 32 IP で 4032 スロット
	for _, tc := range []struct{ free, size int }{
		{4032, 4096}, {3024, 4096}, // ちょうど 75%
		{3023, 2048}, {2016, 2048}, // ちょうど 50%
		{2015, 1024}, {1008, 1024}, // ちょうど 25%
		{1007, 512}, {1, 512},
	} {
		for name, occupy := range map[string]func(*Slot){
			"in use":       func(s *Slot) { s.InUse = true },
			"cooling":      func(s *Slot) { s.LastUsername, s.LastReleasedAt = "bob", now },
			"own, cooling": func(s *Slot) { s.LastUsername, s.LastReleasedAt = "alice", now },
		} {
			t.Run(fmt.Sprintf("%d free, rest %s", tc.free, name), func(t *testing.T) {
				slots := slotsFor(standard(), publicIPs(32)...)
				for i := tc.free; i < len(slots); i++ {
					occupy(&slots[i])
				}
				got, ok := New(standard(), slots, nil, now).Allocate("alice")
				if size := got.End - got.Start + 1; !ok || size != tc.size {
					t.Errorf("got %d ports (%v), want %d", size, ok, tc.size)
				}
			})
		}
	}
}

func TestTierOrderDoesNotMatter(t *testing.T) {
	cfg := standard()
	slices.Reverse(cfg.Tiers)
	expect(t, New(cfg, slotsFor(cfg, ip1), nil, now), "alice", ip1, 1024, 4096)
}

func TestOwnCoolingSlotsAreNotSubtractedTwice(t *testing.T) {
	cfg := standard()
	slots := slotsFor(cfg, publicIPs(32)...)
	// 空きはちょうど 50%。残りはすべて本人の禁止時間中
	release(slots[2016:], "alice", 0)
	p := New(cfg, slots, nil, now)
	for range 100 {
		if got, _ := p.Allocate("alice"); got.End-got.Start+1 != 2048 {
			t.Fatalf("got %v, want 2048 ports", got)
		}
	}
}

func TestAlignment(t *testing.T) {
	t.Run("within one IP", func(t *testing.T) {
		cfg := fixed(2048, 6) // 後ろの 2 スロットは、隣の IP とつながっても 4 スロットにはしない
		p := New(cfg, slotsFor(cfg, ip1, ip2), nil, now)
		expect(t, p, "a", ip1, 1024, 2048)
		expect(t, p, "b", ip2, 1024, 2048)
		expect(t, p, "c", ip1, 3072, 1024)
		expect(t, p, "d", ip2, 3072, 1024)
		expectNone(t, p, "e")
	})
	t.Run("counted from ports.start", func(t *testing.T) {
		cfg := fixed(1024, 5)
		cfg.Start += 512
		slots := slotsFor(cfg, ip1)
		slots[0].InUse = true
		expect(t, New(cfg, slots, nil, now), "a", ip1, 2560, 1024)
	})
	t.Run("missing slot breaks the run", func(t *testing.T) {
		cfg := fixed(1024, 4)
		slots := slices.Delete(slotsFor(cfg, ip1), 1, 2)
		expect(t, New(cfg, slots, nil, now), "a", ip1, 2048, 1024)
	})
	t.Run("ports in a row on two IPs", func(t *testing.T) {
		cfg := fixed(1024, 2)
		slots := []Slot{{IP: ip1, Start: 1024}, {IP: ip2, Start: 1536}}
		expect(t, New(cfg, slots, nil, now), "a", ip1, 1024, 512)
	})
}

func TestReuseDelay(t *testing.T) {
	cfg := fixed(1024, 2)
	for _, tc := range []struct {
		name string
		ago  time.Duration
		ok   bool // 本人以外にも渡せる
	}{
		{"just released", 0, false},
		{"one microsecond short", delay - time.Microsecond, false},
		{"exactly the delay", delay, true},
		{"released in the future", -time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slots := slotsFor(cfg, ip1)
			release(slots, "alice", tc.ago)
			if _, ok := New(cfg, slots, nil, now).Allocate("bob"); ok != tc.ok {
				t.Errorf("other user: got %v, want %v", ok, tc.ok)
			}
			expect(t, New(cfg, slots, nil, now), "alice", ip1, 1024, 1024)
		})
	}
	t.Run("unknown last user is nobody's", func(t *testing.T) {
		slots := slotsFor(cfg, ip1)
		release(slots, "", 0)
		expectNone(t, New(cfg, slots, nil, now), "")
		expectNone(t, New(cfg, slots, nil, now), "alice")
	})
}

func TestPreferOwnBlock(t *testing.T) {
	cfg := fixed(1024, 6)
	t.Run("over never used", func(t *testing.T) {
		slots := slotsFor(cfg, ip1)
		release(slots[4:6], "alice", time.Minute)
		p := New(cfg, slots, nil, now)
		expect(t, p, "bob", ip1, 1024, 1024)
		expect(t, p, "alice", ip1, 3072, 1024)
		expect(t, p, "alice", ip1, 2048, 1024) // 2 台目は残りから
	})
	t.Run("partly own is not preferred", func(t *testing.T) {
		slots := slotsFor(cfg, ip1)
		release(slots[0:1], "alice", time.Minute)
		p := New(cfg, slots, nil, now)
		expect(t, p, "alice", ip1, 2048, 1024)
		expect(t, p, "alice", ip1, 3072, 1024)
		expect(t, p, "alice", ip1, 1024, 1024) // 本人の禁止時間中と空きが混ざっても候補にはなる
	})
	t.Run("size comes first", func(t *testing.T) {
		slots := slotsFor(cfg, ip1)
		release(slots[5:6], "alice", time.Hour)
		expect(t, New(cfg, slots, nil, now), "alice", ip1, 1024, 1024)
	})
	t.Run("oldest among own", func(t *testing.T) {
		slots := slotsFor(cfg, ip1)
		release(slots[2:4], "alice", time.Minute)
		release(slots[4:6], "alice", time.Hour)
		expect(t, New(cfg, slots, nil, now), "alice", ip1, 3072, 1024)
	})
}

func TestPreferLongestUnused(t *testing.T) {
	cfg := fixed(1024, 8)
	slots := slotsFor(cfg, ip1)
	release(slots[0:2], "x", 1*time.Hour)
	release(slots[2:3], "x", 9*time.Hour) // 片方だけ古くても、新しい方の時刻で比べる
	release(slots[3:4], "x", 10*time.Minute)
	release(slots[4:6], "x", 2*time.Hour)
	p := New(cfg, slots, nil, now)
	expect(t, p, "a", ip1, 4096, 1024) // 一度も使われていない
	expect(t, p, "a", ip1, 3072, 1024)
	expect(t, p, "a", ip1, 1024, 1024)
	expect(t, p, "a", ip1, 2048, 1024)
	expectNone(t, p, "a")
}

func TestHalveWhenFragmented(t *testing.T) {
	cfg := fixed(4096, 8)
	slots := slotsFor(cfg, ip1)
	slots[1].InUse, slots[5].InUse = true, true
	p := New(cfg, slots, nil, now)
	for _, start := range []int{2048, 4096} {
		expect(t, p, "a", ip1, start, 1024)
	}
	for _, start := range []int{1024, 3072} {
		expect(t, p, "a", ip1, start, 512)
	}
	expectNone(t, p, "a")
}

func TestBusyRanges(t *testing.T) {
	cfg := fixed(512, 4)
	p := New(cfg, slotsFor(cfg, ip1), []Range{
		{ip1, 1535, 1536}, // 1 番目の最後と 2 番目の最初のポート
		{netip.MustParseAddr("::ffff:203.0.113.32"), 2100, 2100},
		{ip2, 1024, 65535}, // 一覧にない IP
	}, now)
	expect(t, p, "a", ip1, 2560, 512)
	expectNone(t, p, "a")
}

func TestBrokenConfigNeverLeavesTheRange(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"start below 1024":     func(c *Config) { c.Start = 512 },
		"start negative":       func(c *Config) { c.Start = -512 },
		"end above 65535":      func(c *Config) { c.End = 70000 },
		"end inside a slot":    func(c *Config) { c.End = 65000 },
		"end before start":     func(c *Config) { c.End = 1000 },
		"zero slot size":       func(c *Config) { c.SlotSize = 0 },
		"negative slot size":   func(c *Config) { c.SlotSize = -512 },
		"huge slot size":       func(c *Config) { c.SlotSize = math.MaxInt },
		"slot size changed":    func(c *Config) { c.SlotSize = 768 },
		"no tiers":             func(c *Config) { c.Tiers = nil },
		"no tier for the rest": func(c *Config) { c.Tiers = []Tier{{0.9, 4096}} },
		"odd tier size":        func(c *Config) { c.Tiers = []Tier{{0, 1700}} },
		"tiny tier size":       func(c *Config) { c.Tiers = []Tier{{0, 1}} },
		"huge tier size":       func(c *Config) { c.Tiers = []Tier{{0, math.MaxInt}} },
		"negative tier size":   func(c *Config) { c.Tiers = []Tier{{0, -4096}} },
		"NaN tier":             func(c *Config) { c.Tiers = []Tier{{math.NaN(), 4096}} },
	} {
		t.Run(name, func(t *testing.T) {
			var slots []Slot
			for start := -1024; start <= 70000; start += 512 {
				slots = append(slots, Slot{IP: ip1, Start: start})
			}
			cfg := standard()
			change(&cfg)
			p := New(cfg, slots, nil, now)
			var taken []Range
			for {
				got, ok := p.Allocate("alice")
				if !ok {
					break
				}
				if got.Start < max(1024, cfg.Start) || got.End > min(65535, cfg.End) || got.End < got.Start {
					t.Fatalf("out of range: %v", got)
				}
				for _, r := range taken {
					if got.Start <= r.End && r.Start <= got.End {
						t.Fatalf("%v overlaps %v", got, r)
					}
				}
				taken = append(taken, got)
			}
		})
	}
	expectNone(t, New(standard(), nil, nil, now), "alice")
}

func TestSameInputSameResult(t *testing.T) {
	cfg := standard()
	slots := slotsFor(cfg, publicIPs(4)...)
	release(slots[100:200], "alice", time.Hour)
	release(slots[300:310], "bob", time.Minute)
	run := func() (out []Range) {
		before := slices.Clone(slots)
		p := New(cfg, slots, nil, now)
		for _, u := range []string{"alice", "bob", "carol", "alice", "dave"} {
			r, _ := p.Allocate(u)
			out = append(out, r)
		}
		if !slices.Equal(before, slots) {
			t.Fatal("New or Allocate changed the caller's slots")
		}
		return out
	}
	want := run()
	rng := rand.New(rand.NewPCG(1, 1))
	for range 10 {
		rng.Shuffle(len(slots), func(i, j int) { slots[i], slots[j] = slots[j], slots[i] })
		if got := run(); !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}
