package allocator

import (
	"fmt"
	"sort"

	"jogiken.com/internet/pba-manager/internal/config"
)

// PoolKey returns the Redis sorted-set key for a given public IP.
func PoolKey(ip string) string {
	return fmt.Sprintf("pba:pool:%s", ip)
}

// AllPoolKeys returns sorted Redis keys for all public IPs.
func AllPoolKeys(publicIPs []string) []string {
	keys := make([]string, len(publicIPs))
	for i, ip := range publicIPs {
		keys[i] = PoolKey(ip)
	}
	return keys
}

// TotalSlots returns the total number of min-sized slots across all public IPs.
func TotalSlots(publicIPs []string, portStart, portEnd, minSlotSize int) int {
	slotsPerIP := (portEnd - portStart + 1) / minSlotSize
	return len(publicIPs) * slotsPerIP
}

// SlotStarts returns all port_start values for a given IP range and slot size,
// in ascending order.
func SlotStarts(portStart, portEnd, slotSize int) []int {
	var starts []int
	for p := portStart; p+slotSize-1 <= portEnd; p += slotSize {
		starts = append(starts, p)
	}
	return starts
}

// DetermineN returns the number of min-sized slots to allocate based on the
// current free ratio and the configured tiers. Tiers are evaluated in
// descending FreeRatioMin order so the most generous allocation is preferred.
func DetermineN(freeRatio float64, tiers []config.Tier, minSlotSize int) int {
	sorted := make([]config.Tier, len(tiers))
	copy(sorted, tiers)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].FreeRatioMin > sorted[j].FreeRatioMin
	})
	for _, t := range sorted {
		if freeRatio >= t.FreeRatioMin {
			n := t.BlockSize / minSlotSize
			if n < 1 {
				n = 1
			}
			return n
		}
	}
	return 1
}

// AllocLuaScript is a Lua script for Redis that atomically finds and claims
// N consecutive min-sized slots from any of the provided pool keys.
//
// KEYS: pool key per public IP, e.g. ["pba:pool:1.2.3.4", ...]
// ARGV: [N, slot_size]
//
// Returns: [ip_string, port_start_string, port_end_string] on success, or false.
const AllocLuaScript = `
local N = tonumber(ARGV[1])
local slot_size = tonumber(ARGV[2])

for _, pool_key in ipairs(KEYS) do
    local all = redis.call('ZRANGE', pool_key, 0, -1, 'WITHSCORES')
    if #all >= N * 2 then
        local run_start = nil
        local run_len = 0
        local prev_score = nil

        for i = 1, #all, 2 do
            local score = tonumber(all[i+1])
            if prev_score == nil or score == prev_score + slot_size then
                if run_len == 0 then run_start = i end
                run_len = run_len + 1
                if run_len >= N then
                    local to_remove = {}
                    for j = run_start, run_start + (N-1)*2, 2 do
                        table.insert(to_remove, all[j])
                    end
                    redis.call('ZREM', pool_key, unpack(to_remove))
                    local ip = pool_key:match('pba:pool:(.*)')
                    local port_start = tonumber(all[run_start+1])
                    return {ip, tostring(port_start), tostring(port_start + N*slot_size - 1)}
                end
            else
                run_start = i
                run_len = 1
            end
            prev_score = score
        end
    end
end
return false
`
