package libv2ray

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/xtls/xray-core/features/outbound"
)

// Proxy status queries.
//
// A proxy is ACTIVE unless it is known to be dead:
//   - observatory / burstObservatory reports it as not alive, or
//   - the watchdog currently has it marked dead (cooldown not over).
//
// Proxies that were not probed yet (no observatory status) and that have no bad traffic
// are not known to be dead, so they count as active.
//
// The proxies are the outbounds whose tag starts with outboundPrefix (the same prefix as
// in the balancer selector). They are ordered naturally by tag (proxy-0, proxy-1, ...,
// proxy-10), so index i of the flags array corresponds to index i of GetProxyTags.

// --- dead marks published by the watchdog (read-only for the queries below) ---

var (
	wdDeadMu sync.Mutex
	wdDead   = make(map[*CoreController]map[string]int64) // controller -> tag -> deadUntil (bootTimeMs)
)

func wdSetDead(x *CoreController, tag string, until int64) {
	wdDeadMu.Lock()
	defer wdDeadMu.Unlock()
	m := wdDead[x]
	if m == nil {
		m = make(map[string]int64)
		wdDead[x] = m
	}
	m[tag] = until
}

func wdClearDead(x *CoreController) {
	wdDeadMu.Lock()
	defer wdDeadMu.Unlock()
	delete(wdDead, x)
}

func wdIsDead(x *CoreController, tag string, now int64) bool {
	wdDeadMu.Lock()
	defer wdDeadMu.Unlock()
	return wdDead[x][tag] > now // a missing map or tag yields 0
}

// --- queries ---

type proxyStatus struct {
	tag    string
	active bool
}

func (x *CoreController) proxyStatuses(outboundPrefix string) ([]proxyStatus, error) {
	if outboundPrefix == "" {
		return nil, fmt.Errorf("outboundPrefix must not be empty")
	}
	inst := x.coreInstance
	if inst == nil {
		return nil, fmt.Errorf("core instance is nil")
	}
	om, ok := inst.GetFeature(outbound.ManagerType()).(outbound.Manager)
	if !ok {
		return nil, fmt.Errorf("outbound manager is not available")
	}
	hs, ok := om.(outbound.HandlerSelector)
	if !ok {
		return nil, fmt.Errorf("outbound manager does not support selection by prefix")
	}

	tags := append([]string(nil), hs.Select([]string{outboundPrefix})...)
	sort.Slice(tags, func(i, j int) bool { return naturalLess(tags[i], tags[j]) })

	obsDead := x.wdObservatoryDead()
	now := bootTimeMs()

	res := make([]proxyStatus, 0, len(tags))
	for _, tag := range tags {
		res = append(res, proxyStatus{
			tag:    tag,
			active: !obsDead[tag] && !wdIsDead(x, tag, now),
		})
	}
	return res, nil
}

// CountActiveProxies returns the number of active proxies among the outbounds whose tag
// starts with outboundPrefix.
func (x *CoreController) CountActiveProxies(outboundPrefix string) (int32, error) {
	st, err := x.proxyStatuses(outboundPrefix)
	if err != nil {
		return 0, err
	}
	var n int32
	for _, s := range st {
		if s.active {
			n++
		}
	}
	return n, nil
}

// GetProxyActiveFlags returns one byte per proxy: 1 = active, 0 = not active.
// The order is the same as in GetProxyTags.
//
// gomobile cannot return []bool, so the flags are bytes (Java byte[]).
func (x *CoreController) GetProxyActiveFlags(outboundPrefix string) ([]byte, error) {
	st, err := x.proxyStatuses(outboundPrefix)
	if err != nil {
		return nil, err
	}
	flags := make([]byte, len(st))
	for i, s := range st {
		if s.active {
			flags[i] = 1
		}
	}
	return flags, nil
}

// GetProxyTags returns the proxy tags, comma-separated, in the same order as
// GetProxyActiveFlags.
func (x *CoreController) GetProxyTags(outboundPrefix string) (string, error) {
	st, err := x.proxyStatuses(outboundPrefix)
	if err != nil {
		return "", err
	}
	tags := make([]string, len(st))
	for i, s := range st {
		tags[i] = s.tag
	}
	return strings.Join(tags, ","), nil
}

// naturalLess compares strings so that digit runs are compared as numbers:
// "proxy-2" < "proxy-10".
func naturalLess(a, b string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			si := i
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			sj := j
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			na := strings.TrimLeft(a[si:i], "0")
			nb := strings.TrimLeft(b[sj:j], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			continue
		}
		if a[i] != b[j] {
			return a[i] < b[j]
		}
		i++
		j++
	}
	return len(a)-i < len(b)-j
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}
