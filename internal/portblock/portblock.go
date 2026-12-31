// Package portblock は、新しい接続に渡すポートの範囲（ブロック）を選ぶ。
//
// DB にも時計にも触れない計算だけを受け持つ。sync ごとに、読み取ったスロットの
// 状態から Pool を 1 つ作り、新しい接続の数だけ Allocate を呼ぶ。
package portblock

import (
	"cmp"
	"net/netip"
	"slices"
	"time"
)

// 設定を誤っても、この範囲の外のポートは渡さない。
const (
	minPort = 1024 // 1024 未満は well-known port
	maxPort = 65535
)

// Config はポートの設定。値の矛盾は設定の検査で見つけるので、ここではエラーにしない。
// 誤った設定では割り当てられるスロットが減るだけで、範囲外のポートを渡すことはない。
type Config struct {
	Start, End int // 割当に使うポートの両端。どちらも含む
	SlotSize   int
	Tiers      []Tier        // 順序は問わない
	ReuseDelay time.Duration // 解放したスロットを別の人に渡すまでの時間
}

// Tier は、空き率が FreeMin 以上のときに渡すポート数。
type Tier struct {
	FreeMin float64
	Size    int
}

// Slot は、sync の時点でのスロット 1 つの状態。
type Slot struct {
	IP             netip.Addr
	Start          int
	InUse          bool
	LastReleasedAt time.Time // ゼロ値は、一度も使われていないことを表す
	LastUsername   string    // 最後に使った人。空なら不明で、誰のものとも扱わない
}

// Range は、1 つの公開 IP の中の連続したポート。両端を含む。
type Range struct {
	IP         netip.Addr
	Start, End int
}

// Pool は 1 回の sync の間のスロットの状態。割り当てた分を覚えるので、
// 続けて Allocate を呼んでも同じスロットは 2 度渡さない。
type Pool struct {
	cfg   Config
	slots []slot // 公開 IP、ポートの順
	free  int    // 空き率の分子。使用中でなく、再利用禁止時間も過ぎたスロットの数
}

type slot struct {
	Slot
	free bool
}

// New は時刻 now での Pool を作る。slots は有効なスロットの一覧で、順序は問わないが、
// 同じスロットを 2 度含めてはいけない。busy と一部でも重なるスロットは使用中として扱う。
func New(cfg Config, slots []Slot, busy []Range, now time.Time) *Pool {
	p := &Pool{cfg: cfg}
	for _, s := range slots {
		if !cfg.contains(s.Start) {
			continue
		}
		s.IP = s.IP.Unmap()
		s.InUse = s.InUse || slices.ContainsFunc(busy, func(r Range) bool {
			return r.IP.Unmap() == s.IP && r.Start < s.Start+cfg.SlotSize && s.Start <= r.End
		})
		// ちょうど ReuseDelay が過ぎた時点から渡せる
		free := !s.InUse && (s.LastReleasedAt.IsZero() || now.Sub(s.LastReleasedAt) >= cfg.ReuseDelay)
		if free {
			p.free++
		}
		p.slots = append(p.slots, slot{s, free})
	}
	slices.SortFunc(p.slots, func(a, b slot) int {
		return cmp.Or(a.IP.Compare(b.IP), cmp.Compare(a.Start, b.Start))
	})
	return p
}

// contains は、start から始まるスロットが設定の範囲に収まり、区切りも合うかを返す。
func (c Config) contains(start int) bool {
	return c.SlotSize > 0 &&
		start >= max(c.Start, minPort) &&
		start <= min(c.End, maxPort)-c.SlotSize+1 &&
		(start-c.Start)%c.SlotSize == 0
}

// Allocate は username に渡すブロックを 1 つ選び、使用中にする。
// スロット 1 つ分の空きもなければ false を返す。
func (p *Pool) Allocate(username string) (Range, bool) {
	for n := p.slotsPerBlock(); n >= 1; n /= 2 {
		block := p.find(username, n)
		if block == nil {
			continue
		}
		for i := range block {
			if block[i].free {
				p.free--
			}
			block[i].InUse, block[i].free = true, false
		}
		return Range{
			IP:    block[0].IP,
			Start: block[0].Start,
			End:   block[n-1].Start + p.cfg.SlotSize - 1,
		}, true
	}
	return Range{}, false
}

// slotsPerBlock は、今の空き率で渡すブロックの大きさをスロットの数で返す。
func (p *Pool) slotsPerBlock() int {
	if len(p.slots) == 0 {
		return 0
	}
	ratio := float64(p.free) / float64(len(p.slots))
	best := Tier{FreeMin: -1}
	for _, t := range p.cfg.Tiers {
		if ratio >= t.FreeMin && t.FreeMin > best.FreeMin {
			best = t
		}
	}
	return max(best.Size/p.cfg.SlotSize, 1)
}

// find は username に渡せる n スロットの範囲から最もよいものを返す。なければ nil を返す。
// 順位が同じなら、公開 IP、ポートの順で先にあるものを選ぶ。
func (p *Pool) find(username string, n int) []slot {
	var best []slot
	var bestOwn bool
	var bestReleased time.Time
	for i := 0; i+n <= len(p.slots); i++ {
		block := p.slots[i : i+n]
		first, last := &block[0], &block[n-1]
		if (first.Start-p.cfg.Start)/p.cfg.SlotSize%n != 0 ||
			last.IP != first.IP || last.Start != first.Start+(n-1)*p.cfg.SlotSize {
			continue
		}
		usable, own, released := inspect(block, username)
		if !usable {
			continue
		}
		if best == nil || own && !bestOwn || own == bestOwn && released.Before(bestReleased) {
			best, bestOwn, bestReleased = block, own, released
		}
	}
	return best
}

// inspect は、block の全スロットを username に渡せるか、全スロットを本人が最後に使ったか、
// 最後に解放されたのはいつかを返す。一度も使われていないスロットは、最も古いものとして扱う。
func inspect(block []slot, username string) (usable, own bool, released time.Time) {
	own = true
	for i := range block {
		s := &block[i]
		mine := username != "" && s.LastUsername == username
		// 本人のスロットは、禁止時間中でも本人には渡せる
		if s.InUse || !s.free && !mine {
			return false, false, time.Time{}
		}
		own = own && mine
		if s.LastReleasedAt.After(released) {
			released = s.LastReleasedAt
		}
	}
	return true, own, released
}
