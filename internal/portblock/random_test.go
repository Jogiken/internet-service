package portblock

import (
	"fmt"
	"math/rand/v2"
	"net/netip"
	"testing"
	"time"
)

// 接続と切断を乱数で繰り返し、割り当てるたびに規則を守っているか確かめる。
// 種は固定なので、失敗した種の名前を -run に渡せば同じ手順を再現できる。
func TestRandomConnections(t *testing.T) {
	for seed := range uint64(30) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			randomConnections(t, rand.New(rand.NewPCG(seed, 0)))
		})
	}
}

// port は 1 つのポートの履歴。割当の規則を、スロットではなくポートごとに確かめるために使う。
type port struct {
	holder   string // 使用中の人。空なら誰も使っていない
	last     string
	released time.Time
}

func randomConnections(t *testing.T, rng *rand.Rand) {
	const slotSize = 4 // ポートを 1 つずつ調べても速く終わる大きさ
	cfg := Config{
		Start: 1024 + slotSize*rng.IntN(4), SlotSize: slotSize, ReuseDelay: 5 * time.Second,
		Tiers: []Tier{{0.75, 8 * slotSize}, {0.50, 4 * slotSize}, {0.25, 2 * slotSize}, {0, slotSize}},
	}
	cfg.End = cfg.Start + slotSize*(8+rng.IntN(24)) - 1
	ips := publicIPs(1 + rng.IntN(3))
	ports := map[netip.Addr][]port{} // 添字は cfg.Start から数えた位置
	for _, ip := range ips {
		ports[ip] = make([]port, cfg.End-cfg.Start+1)
	}

	// 種ごとに混み具合を変え、空いた状況も枯渇も通るようにする
	leave, arrive, step := 1+rng.IntN(3), 2+rng.IntN(4), 1+rng.IntN(5)
	clock := now
	var active, leftover []Range
	pick := func(from *[]Range) Range { // 1 つ取り出す
		i := rng.IntN(len(*from))
		r := (*from)[i]
		(*from)[i] = (*from)[len(*from)-1]
		*from = (*from)[:len(*from)-1]
		return r
	}
	span := func(r Range) []port { return ports[r.IP][r.Start-cfg.Start : r.End-cfg.Start+1] }

	for range 150 {
		clock = clock.Add(time.Duration(rng.IntN(step+1)) * time.Second) // 禁止時間ちょうども起こる
		for rng.IntN(4) < leave && len(active) > 0 {
			r := pick(&active)
			for i := range span(r) {
				p := &span(r)[i]
				p.last, p.holder, p.released = p.holder, "", clock
			}
			if rng.IntN(4) == 0 {
				leftover = append(leftover, r) // agent がまだ消せていない設定
			}
		}
		if rng.IntN(3) == 0 && len(leftover) > 0 {
			pick(&leftover)
		}

		var slots []Slot
		for _, ip := range ips {
			for at := 0; at < len(ports[ip]); at += slotSize {
				p := ports[ip][at]
				slots = append(slots, Slot{ip, cfg.Start + at, p.holder != "", p.released, p.last})
			}
		}
		pool := New(cfg, slots, leftover, clock)
		for range rng.IntN(arrive) {
			user := string(rune('a' + rng.IntN(8)))
			got, ok := pool.Allocate(user)
			checkChoice(t, cfg, ips, ports, leftover, clock, user, got, ok)
			if !ok {
				continue
			}
			for i := range span(got) {
				span(got)[i].holder = user
			}
			active = append(active, got)
		}
	}
}

// checkChoice は、user への割当 got を、全候補を並べ直して確かめる。
func checkChoice(t *testing.T, cfg Config, ips []netip.Addr, ports map[netip.Addr][]port,
	busy []Range, clock time.Time, user string, got Range, ok bool) {
	t.Helper()
	blocked := func(ip netip.Addr, n int) bool {
		for _, b := range busy {
			if b.IP == ip && b.Start <= n && n <= b.End {
				return true
			}
		}
		return ports[ip][n-cfg.Start].holder != ""
	}
	cooling := func(p port) bool { return !p.released.IsZero() && clock.Before(p.released.Add(cfg.ReuseDelay)) }

	free, total := 0, 0
	for _, ip := range ips {
		for i, p := range ports[ip] {
			total++
			if !blocked(ip, cfg.Start+i) && !cooling(p) {
				free++
			}
		}
	}
	size := cfg.SlotSize
	for _, tier := range []struct{ quarters, slots int }{{1, 2}, {2, 4}, {3, 8}} {
		if 4*free >= tier.quarters*total {
			size = tier.slots * cfg.SlotSize
		}
	}

	for ; size >= cfg.SlotSize; size /= 2 {
		var want Range
		var wantOwn, found bool
		var wantLast time.Time
		for _, ip := range ips {
			for start := cfg.Start; start+size-1 <= cfg.End; start += size {
				usable, own, last := true, true, time.Time{}
				for n := start; n < start+size; n++ {
					p := ports[ip][n-cfg.Start]
					usable = usable && !blocked(ip, n) && (p.last == user || !cooling(p))
					own = own && p.last == user
					if p.released.After(last) {
						last = p.released
					}
				}
				if usable && (!found || own && !wantOwn || own == wantOwn && last.Before(wantLast)) {
					want, wantOwn, wantLast, found = Range{ip, start, start + size - 1}, own, last, true
				}
			}
		}
		if found {
			if !ok || got != want {
				t.Fatalf("%s at %v: got %v (%v), want %v", user, clock, got, ok, want)
			}
			return
		}
	}
	if ok {
		t.Fatalf("%s at %v: got %v, want exhausted", user, clock, got)
	}
}
