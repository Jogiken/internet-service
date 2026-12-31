package portblock

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"testing"
	"time"
)

// site は、公開 IP 32 個（4032 スロット）の構成を時間の順に動かす。
type site struct {
	cfg    Config
	clock  time.Time
	slots  []Slot
	index  map[netip.Addr]int // IP の最初のスロットの位置
	active map[string]Range
}

func newSite() *site {
	s := &site{cfg: standard(), clock: now, index: map[netip.Addr]int{}, active: map[string]Range{}}
	s.slots = slotsFor(s.cfg, publicIPs(32)...)
	for i := range s.slots {
		if s.slots[i].Start == s.cfg.Start {
			s.index[s.slots[i].IP] = i
		}
	}
	return s
}

func (s *site) slotsIn(r Range) []Slot {
	base := s.index[r.IP] - s.cfg.Start/s.cfg.SlotSize
	return s.slots[base+r.Start/s.cfg.SlotSize : base+r.End/s.cfg.SlotSize+1]
}

// connect は 1 回の sync で users に割り当て、失敗した人数を返す。
func (s *site) connect(users ...string) (failed int) {
	p := New(s.cfg, s.slots, nil, s.clock)
	for _, u := range users {
		r, ok := p.Allocate(u)
		if !ok {
			failed++
			continue
		}
		for i := range s.slotsIn(r) {
			s.slotsIn(r)[i].InUse = true
		}
		s.active[u] = r
	}
	return failed
}

func (s *site) disconnect(users ...string) {
	for _, u := range users {
		block := s.slotsIn(s.active[u])
		for i := range block {
			block[i].InUse, block[i].LastUsername, block[i].LastReleasedAt = false, u, s.clock
		}
		delete(s.active, u)
	}
}

func (s *site) sizes() map[int]int {
	out := map[int]int{}
	for _, r := range s.active {
		out[r.End-r.Start+1]++
	}
	return out
}

func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("user%04d", i)
	}
	return out
}

// 設計で見積もった、4032 スロットに順に接続したときの切り替わり。
func TestEstimateSequential(t *testing.T) {
	s := newSite()
	if failed := s.connect(names(1888)...); failed != 1 {
		t.Errorf("%d of 1888 failed, want only the last one", failed)
	}
	first := 0
	order := names(1888)
	for _, tc := range []struct{ last, size int }{{127, 4096}, {378, 2048}, {881, 1024}, {1887, 512}} {
		for i := first; i < tc.last; i++ {
			if r := s.active[order[i]]; r.End-r.Start+1 != tc.size {
				t.Fatalf("person %d got %v, want %d ports", i+1, r, tc.size)
			}
		}
		first = tc.last
	}
}

// 設計で見積もった、1000 人での 4 つの状況。
func TestEstimate1000(t *testing.T) {
	check := func(t *testing.T, s *site, failed int, want map[int]int) {
		t.Helper()
		if got := s.sizes(); failed != 0 || !maps.Equal(got, want) {
			t.Fatalf("%d failed, sizes %v; want 0 failed, %v", failed, got, want)
		}
	}
	t.Run("sequential, then all reconnect", func(t *testing.T) {
		s, users := newSite(), names(1000)
		check(t, s, s.connect(users...), map[int]int{4096: 127, 2048: 251, 1024: 503, 512: 119})
		s.disconnect(users...)
		check(t, s, s.connect(users...), map[int]int{512: 1000})
	})
	// 1000 人が接続したまま、140 秒ごとに 20 人が入れ替わる（1 人の接続は平均で約 2 時間）
	for _, population := range []int{1000, 3000} {
		t.Run(fmt.Sprintf("churn among %d users, then all reconnect", population), func(t *testing.T) {
			t.Parallel()
			s, users := newSite(), names(population)
			rng := rand.New(rand.NewPCG(1, 0))
			if failed := s.connect(users[:1000]...); failed != 0 {
				t.Fatalf("%d of 1000 failed", failed)
			}
			for range 250 {
				s.clock = s.clock.Add(140 * time.Second)
				rng.Shuffle(1000, func(i, j int) { users[i], users[j] = users[j], users[i] })
				s.disconnect(users[:20]...)
				for i := range 20 {
					if population > 1000 {
						j := 1000 + rng.IntN(population-1000)
						users[i], users[j] = users[j], users[i]
					}
				}
				if failed := s.connect(users[:20]...); failed != 0 {
					t.Fatalf("%d of 20 failed at %v", failed, s.clock)
				}
			}
			// 一度も入れ替わらなかった人は、最初の大きさのまま残る
			if got := s.sizes(); got[1024] < 980 {
				t.Errorf("after churn: sizes %v; want almost all 1024", got)
			}
			s.disconnect(users[:1000]...)
			check(t, s, s.connect(users[:1000]...), map[int]int{1024: 1000})
		})
	}
}

// 1 回の sync で 1000 人に割り当てる時間。
func BenchmarkAllocate1000(b *testing.B) {
	users := names(1000)
	reconnect := newSite()
	reconnect.connect(users...)
	reconnect.disconnect(users...)

	// 空きは 50% あるのに 1 つおきで、毎回 512 まで探し直す
	fragmented := newSite()
	for i := range fragmented.slots {
		fragmented.slots[i].InUse = i%2 == 1
	}
	for name, s := range map[string]*site{"empty": newSite(), "reconnect": reconnect, "fragmented": fragmented} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				p := New(s.cfg, s.slots, nil, s.clock)
				for _, u := range users {
					if _, ok := p.Allocate(u); !ok {
						b.Fatal("exhausted")
					}
				}
			}
		})
	}
}
