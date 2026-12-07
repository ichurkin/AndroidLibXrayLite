package libv2ray

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/routing"
	corestats "github.com/xtls/xray-core/features/stats"
	"golang.org/x/sys/unix"
)

// Passive watchdog for balancer outbounds.
//
// Version for Xray-Core v26.2.6: features/stats.Manager has no VisitCounters there, so
// the proxy outbounds are enumerated through the outbound manager (HandlerSelector) and
// their counters are read by name with GetCounter.
//
// It watches real user traffic per outbound through the in-process stats manager
// (no gRPC) and, when a proxy looks stuck, pins the balancer to a healthy one via
// routing.BalancerOverrider (the same mechanism as RoutingService.OverrideBalancerTarget).
//
// A proxy is considered stuck when a noticeable amount of uplink goes into it during
// an interval while its downlink is almost zero, for several intervals in a row.
//
// Requirements in the Xray config:
//   - "stats": {} and policy.system.statsOutboundUplink/statsOutboundDownlink = true
//   - a balancer in routing.balancers whose selector matches outboundPrefix
//
// NOTE: the watchdog only reads counters (it never resets them). If other code resets
// them (e.g. QueryAllOutboundTrafficStats), a drop of a counter is treated as a reset
// and the new value is used as the delta.

const (
	wdDefaultIntervalSec = 10
	wdDefaultMinUplink   = 2 * 1024 // "the user is really sending data"
	wdDefaultMinDownlink = 512      // "a response has arrived"
	wdDefaultStrikes     = 3        // consecutive intervals
	wdDefaultCooldownSec = 60       // how long a proxy stays marked dead
)

type wdConfig struct {
	balancerTag    string
	outboundPrefix string
	interval       time.Duration
	minUplink      int64
	minDownlink    int64
	strikesToDead  int
	cooldown       time.Duration
}

// wdTagState is the state of a single proxy.
type wdTagState struct {
	seen       bool  // whether there is a previous measurement
	up, down   int64 // previous counter values
	recentDown int64 // downlink during the last interval
	strikes    int   // consecutive intervals of "we send, but nothing comes back"
	deadUntil  int64 // bootTimeMs() until which the proxy is considered dead (0 = alive)
}

type wdTraffic struct {
	up, down int64
}

type wdHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

var (
	wdMu      sync.Mutex
	wdHandles = make(map[*CoreController]*wdHandle)
)

// StartWatchdog starts the watchdog with default parameters.
//
// balancerTag is the tag of the balancer in the Xray routing config (e.g. "proxy-balancer"),
// outboundPrefix is the common prefix of the proxy outbound tags (e.g. "proxy-").
// It must match the balancer's selector.
func (x *CoreController) StartWatchdog(balancerTag string, outboundPrefix string) error {
	return x.StartWatchdogEx(balancerTag, outboundPrefix,
		wdDefaultIntervalSec, wdDefaultMinUplink, wdDefaultMinDownlink,
		wdDefaultStrikes, wdDefaultCooldownSec)
}

// StartWatchdogEx starts the watchdog with explicit parameters. Non-positive values
// fall back to the defaults.
func (x *CoreController) StartWatchdogEx(
	balancerTag string,
	outboundPrefix string,
	intervalSec int32,
	minUplinkBytes int64,
	minDownlinkBytes int64,
	strikesToDead int32,
	cooldownSec int32,
) error {
	if balancerTag == "" || outboundPrefix == "" {
		return fmt.Errorf("watchdog: balancerTag and outboundPrefix must not be empty")
	}
	if x.statsManager == nil {
		return fmt.Errorf("watchdog: stats manager is not initialized")
	}

	if intervalSec <= 0 {
		intervalSec = wdDefaultIntervalSec
	}
	if minUplinkBytes <= 0 {
		minUplinkBytes = wdDefaultMinUplink
	}
	if minDownlinkBytes <= 0 {
		minDownlinkBytes = wdDefaultMinDownlink
	}
	if strikesToDead <= 0 {
		strikesToDead = wdDefaultStrikes
	}
	if cooldownSec <= 0 {
		cooldownSec = wdDefaultCooldownSec
	}

	cfg := wdConfig{
		balancerTag:    balancerTag,
		outboundPrefix: outboundPrefix,
		interval:       time.Duration(intervalSec) * time.Second,
		minUplink:      minUplinkBytes,
		minDownlink:    minDownlinkBytes,
		strikesToDead:  int(strikesToDead),
		cooldown:       time.Duration(cooldownSec) * time.Second,
	}

	wdMu.Lock()
	defer wdMu.Unlock()

	if _, running := wdHandles[x]; running {
		return fmt.Errorf("watchdog: already running")
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &wdHandle{cancel: cancel, done: make(chan struct{})}
	wdHandles[x] = h
	go x.watchdogLoop(ctx, cfg, h.done)
	emitLog(LogLevelInfo, "watchdog", fmt.Sprintf("started: balancer=%s prefix=%s interval=%s",
		cfg.balancerTag, cfg.outboundPrefix, cfg.interval))
	return nil
}

// StopWatchdog stops the watchdog, waits for it to exit and clears the balancer override.
// It is safe to call when the watchdog is not running. Call it from your core stop path.
func (x *CoreController) StopWatchdog() {
	wdMu.Lock()
	h := wdHandles[x]
	delete(wdHandles, x)
	wdMu.Unlock()

	if h == nil {
		return
	}
	h.cancel()
	<-h.done
	emitLog(LogLevelInfo, "watchdog", "stopped")
}

func (x *CoreController) watchdogLoop(ctx context.Context, cfg wdConfig, done chan struct{}) {
	defer close(done)
	defer wdClearDead(x)

	states := make(map[string]*wdTagState)
	var lastTick int64

	// Clear the override on exit so traffic is not left pinned to a single proxy.
	defer func() {
		if bo, err := x.wdOverrider(); err == nil {
			if cur, err := bo.GetOverrideTarget(cfg.balancerTag); err == nil && cur != "" {
				_ = bo.SetOverrideTarget(cfg.balancerTag, "")
			}
		}
	}()

	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lastTick = x.watchdogTick(cfg, states, lastTick)
		}
	}
}

// wdOverrider returns the router of the current core instance as a BalancerOverrider.
// It is looked up on every tick because the instance can be restarted.
func (x *CoreController) wdOverrider() (routing.BalancerOverrider, error) {
	inst := x.coreInstance
	if inst == nil {
		return nil, fmt.Errorf("core instance is nil")
	}
	bo, ok := inst.GetFeature(routing.RouterType()).(routing.BalancerOverrider)
	if !ok || bo == nil {
		return nil, fmt.Errorf("router does not support balancer override")
	}
	return bo, nil
}

// watchdogTick performs one measurement and returns the timestamp of this tick (unix ms).
func (x *CoreController) watchdogTick(cfg wdConfig, states map[string]*wdTagState, lastTick int64) (newTick int64) {
	newTick = lastTick
	defer func() {
		if r := recover(); r != nil {
			emitError("watchdog", fmt.Sprint("recovered from panic: ", r))
		}
	}()

	sm := x.statsManager
	if sm == nil {
		return
	}

	// CLOCK_BOOTTIME keeps running during device sleep, unlike the ticker (monotonic
	// clock), so a large gap between ticks means the device was asleep.
	now := bootTimeMs()
	wokeUp := lastTick != 0 && now-lastTick > 2*cfg.interval.Milliseconds()
	newTick = now

	// Collect current counters: tag -> {up, down}.
	traffic := x.wdCollect(sm, cfg.outboundPrefix)

	for tag, tr := range traffic {
		s := states[tag]
		if s == nil {
			s = &wdTagState{}
			states[tag] = s
		}

		pu, pd := tr.up, tr.down
		if s.seen {
			pu, pd = s.up, s.down
		}
		if tr.up < pu { // counters were reset (core restart or external reset)
			pu = 0
		}
		if tr.down < pd {
			pd = 0
		}
		du := tr.up - pu
		dd := tr.down - pd
		s.seen = true
		s.up = tr.up
		s.down = tr.down
		s.recentDown = dd

		if wokeUp {
			// After sleep, old connections are often dead (NAT/server timeouts):
			// there is uplink but no response. Do not count this interval.
			s.strikes = 0
			continue
		}

		if dd >= cfg.minDownlink {
			s.strikes = 0
		} else if du >= cfg.minUplink {
			s.strikes++
		} // no traffic at all: leave as is, there is nothing to base a verdict on

		if s.strikes >= cfg.strikesToDead {
			s.deadUntil = now + cfg.cooldown.Milliseconds()
			wdSetDead(x, tag, s.deadUntil) // published for CountActiveProxies etc.
			s.strikes = 0
			emitLog(LogLevelWarning, "watchdog", fmt.Sprintf("%s marked dead for %s", tag, cfg.cooldown))
		}
	}

	x.watchdogDecide(cfg, traffic, states, now)
	return
}

// wdCollect reads the uplink/downlink counters of all outbounds whose tag starts with
// prefix. Outbounds without registered counters are skipped.
func (x *CoreController) wdCollect(sm corestats.Manager, prefix string) map[string]*wdTraffic {
	traffic := make(map[string]*wdTraffic)

	inst := x.coreInstance
	if inst == nil {
		return traffic
	}
	om, ok := inst.GetFeature(outbound.ManagerType()).(outbound.Manager)
	if !ok {
		return traffic
	}
	hs, ok := om.(outbound.HandlerSelector)
	if !ok {
		return traffic
	}

	for _, tag := range hs.Select([]string{prefix}) {
		up := sm.GetCounter("outbound>>>" + tag + ">>>traffic>>>uplink")
		down := sm.GetCounter("outbound>>>" + tag + ">>>traffic>>>downlink")
		if up == nil && down == nil {
			continue
		}
		tr := &wdTraffic{}
		if up != nil {
			tr.up = up.Value()
		}
		if down != nil {
			tr.down = down.Value()
		}
		traffic[tag] = tr
	}
	return traffic
}

// watchdogDecide chooses the balancer override based on which proxies are alive.
func (x *CoreController) watchdogDecide(cfg wdConfig, traffic map[string]*wdTraffic, states map[string]*wdTagState, now int64) {
	bo, err := x.wdOverrider()
	if err != nil {
		emitError("watchdog", err.Error())
		return
	}
	// Read the actual override from the router instead of caching it:
	// the core instance may have been restarted, which drops the override.
	current, err := bo.GetOverrideTarget(cfg.balancerTag)
	if err != nil {
		emitError("watchdog", fmt.Sprintf("balancer %s: %v", cfg.balancerTag, err))
		return
	}

	// Tags that observatory/burstObservatory currently reports as not alive. They are never
	// chosen as an override target, and the end of the watchdog's own cooldown does not
	// bring them back. They do not trigger an override either: the balancer strategy
	// already skips them.
	obsDead := x.wdObservatoryDead()

	var healthy []string
	anyDead := false // dead according to the watchdog itself (real traffic)
	for tag := range traffic {
		if s := states[tag]; s != nil && s.deadUntil > now {
			anyDead = true
		} else if !obsDead[tag] {
			healthy = append(healthy, tag)
		}
	}

	desired := ""
	switch {
	case !anyDead || len(healthy) == 0:
		// Everything is alive or everything is dead: leave the decision to the balancer/fallback.
		desired = ""
	case wdContains(healthy, current):
		desired = current // do not touch it needlessly
	default:
		// Pick the healthy proxy with the best recent downlink (ties: smaller tag).
		best := ""
		var bestDown int64 = -1
		for _, h := range healthy {
			var d int64
			if s := states[h]; s != nil {
				d = s.recentDown
			}
			if d > bestDown || (d == bestDown && h < best) {
				best, bestDown = h, d
			}
		}
		desired = best
	}

	if desired == current {
		return
	}
	if err := bo.SetOverrideTarget(cfg.balancerTag, desired); err != nil {
		emitError("watchdog", fmt.Sprintf("failed to set override: %v", err))
		return
	}
	if desired == "" {
		emitLog(LogLevelInfo, "watchdog", "balancer override cleared")
	} else {
		emitLog(LogLevelInfo, "watchdog", "balancer override -> "+desired)
	}
}

// bootTimeMs returns milliseconds since boot, including time spent in deep sleep
// (CLOCK_BOOTTIME, the same clock as Android's SystemClock.elapsedRealtime()).
// Unlike the wall clock it does not jump when the user changes the time.
func bootTimeMs() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return time.Now().UnixMilli() // should not happen on Android
	}
	return ts.Nano() / int64(time.Millisecond)
}

// wdObservatoryDead returns the outbound tags that observatory / burstObservatory
// currently reports as not alive. The status is read in-process (no gRPC). Outbounds that
// have not been probed yet have no status and are not reported. Returns an empty map if
// there is no observatory.
func (x *CoreController) wdObservatoryDead() map[string]bool {
	dead := make(map[string]bool)
	inst := x.coreInstance
	if inst == nil {
		return dead
	}
	obs, ok := inst.GetFeature(extension.ObservatoryType()).(extension.Observatory)
	if !ok || obs == nil {
		return dead
	}
	msg, err := obs.GetObservation(context.Background())
	if err != nil {
		return dead
	}
	res, ok := msg.(*observatory.ObservationResult)
	if !ok {
		return dead
	}
	for _, st := range res.GetStatus() {
		if !st.GetAlive() {
			dead[st.GetOutboundTag()] = true
		}
	}
	return dead
}

func wdContains(list []string, v string) bool {
	if v == "" {
		return false
	}
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
