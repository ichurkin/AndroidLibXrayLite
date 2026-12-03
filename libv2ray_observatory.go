package libv2ray

import (
	"bytes"
	"fmt"
	"runtime/pprof"
	"strings"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
)

// Pause/resume control for "observatory" and "burstObservatory".
//
// Two modes, chosen automatically:
//
//  1. Patched Xray-Core (xray-observatory-pause.patch): both observers have
//     SetEnabled/IsEnabled. Pausing is instant and exact; works for observatory
//     and burstObservatory.
//
//  2. Unpatched Xray-Core: only the plain "observatory" is supported, emulated with
//     Close()/Start(). burstObservatory cannot be resumed (Close cancels its context
//     for good), so it returns an error. See the notes on the fallback below.
//
// The instance exposes a single observatory feature, so this controls whichever of
// "observatory" / "burstObservatory" is present in the config.

// observatoryToggler is implemented by the patched observers.
type observatoryToggler interface {
	SetEnabled(enabled bool)
	IsEnabled() bool
}

// SetObservatoryEnabled allows (true) or forbids (false) probing by observatory /
// burstObservatory. While forbidden, no new probe rounds are started (no network
// activity, e.g. during Doze) and the last known results are kept.
func (x *CoreController) SetObservatoryEnabled(enabled bool) error {
	err := x.setObservatoryEnabled(enabled)
	if err != nil {
		emitError("observatory", err.Error())
	}
	return err
}

// IsObservatoryEnabled reports whether observatory / burstObservatory probing is allowed.
func (x *CoreController) IsObservatoryEnabled() (bool, error) {
	inst := x.coreInstance
	if inst == nil {
		return false, fmt.Errorf("core instance is nil")
	}
	f := inst.GetFeature(extension.ObservatoryType())
	if f == nil {
		return false, fmt.Errorf("no observatory/burstObservatory in the config")
	}
	if t, ok := f.(observatoryToggler); ok {
		return t.IsEnabled(), nil
	}
	if _, ok := f.(*observatory.Observer); ok {
		st := x.obsState(inst)
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.enabled, nil
	}
	return false, fmt.Errorf("unsupported observatory type")
}

func (x *CoreController) setObservatoryEnabled(enabled bool) error {
	inst := x.coreInstance
	if inst == nil {
		return fmt.Errorf("core instance is nil")
	}
	f := inst.GetFeature(extension.ObservatoryType())
	if f == nil {
		return fmt.Errorf("no observatory/burstObservatory in the config")
	}

	// Mode 1: patched core.
	if t, ok := f.(observatoryToggler); ok {
		if t.IsEnabled() == enabled {
			return nil
		}
		t.SetEnabled(enabled)
		emitLog(LogLevelInfo, "observatory", enabledText(enabled))
		return nil
	}

	// Mode 2: unpatched core, plain observatory only.
	if obs, ok := f.(*observatory.Observer); ok {
		return x.setPlainObservatoryEnabled(inst, obs, enabled)
	}
	return fmt.Errorf("burstObservatory cannot be paused without xray-observatory-pause.patch")
}

func enabledText(enabled bool) string {
	if enabled {
		return "probing enabled"
	}
	return "probing paused"
}

// ---------------------------------------------------------------------------
// Fallback for the unpatched plain observatory.
//
// Disable = Observer.Close(): the background goroutine exits when it notices it. It
// notices after its current sleep (probeInterval), so at most ONE more probe can still
// go out after disabling, and not instantly.
//
// Enable = Observer.Start(), but only after the old background goroutine is gone.
// Start() replaces the shared "finished" flag, so a still-sleeping old goroutine would
// treat the new flag as its own and keep running next to the new one (duplicate probes
// forever). To avoid that, resuming is asynchronous: it waits until no
// observatory.(*Observer).background goroutine exists (found via a goroutine stack
// dump) and only then calls Start(). Enabling therefore may take up to probeInterval
// plus one probe timeout. If the old goroutine does not exit within
// obsResumeTimeout, the observatory is left stopped and an error is reported.
//
// Known limitation: Close() and Start() write the unsynchronized "finished" field, which
// is a data race inside Xray (benign in practice, but flagged by the race detector).
// ---------------------------------------------------------------------------

const (
	obsResumeTimeout = 60 * time.Second
	obsResumePoll    = 300 * time.Millisecond
	obsGoroutineMark = "app/observatory.(*Observer).background("
)

type obsFallbackState struct {
	mu      sync.Mutex
	inst    *core.Instance
	enabled bool
	gen     int // bumped on every change; a pending resume aborts if it changed
}

var (
	obsMu     sync.Mutex
	obsStates = make(map[*CoreController]*obsFallbackState)
)

// obsState returns the fallback state for the current core instance. A restarted core
// has a fresh observer that is enabled, so the state is reset when the instance changes.
func (x *CoreController) obsState(inst *core.Instance) *obsFallbackState {
	obsMu.Lock()
	defer obsMu.Unlock()
	st := obsStates[x]
	if st == nil || st.inst != inst {
		st = &obsFallbackState{inst: inst, enabled: true}
		obsStates[x] = st
	}
	return st
}

func (x *CoreController) setPlainObservatoryEnabled(inst *core.Instance, obs *observatory.Observer, enabled bool) error {
	st := x.obsState(inst)
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.enabled == enabled {
		return nil
	}

	if !enabled {
		if err := obs.Close(); err != nil {
			return fmt.Errorf("failed to stop observatory: %w", err)
		}
		st.enabled = false
		st.gen++
		emitLog(LogLevelInfo, "observatory", "probing paused (stopping after the current interval)")
		return nil
	}

	st.enabled = true
	st.gen++
	go x.resumePlainObservatory(st, inst, obs, st.gen)
	emitLog(LogLevelInfo, "observatory", "probing enabled (resuming when the old probe loop has exited)")
	return nil
}

func (x *CoreController) resumePlainObservatory(st *obsFallbackState, inst *core.Instance, obs *observatory.Observer, gen int) {
	deadline := time.Now().Add(obsResumeTimeout)
	for {
		st.mu.Lock()
		if st.gen != gen || x.coreInstance != inst {
			st.mu.Unlock() // superseded by another call, or the core was restarted
			return
		}
		if countObserverLoops() == 0 {
			err := obs.Start()
			st.mu.Unlock()
			if err != nil {
				emitError("observatory", "failed to resume: "+err.Error())
			} else {
				emitLog(LogLevelInfo, "observatory", "probing resumed")
			}
			return
		}
		if time.Now().After(deadline) {
			st.enabled = false // stays stopped; the caller can try enabling again
			st.mu.Unlock()
			emitError("observatory", "old probe loop did not exit in time; observatory left stopped")
			return
		}
		st.mu.Unlock()
		time.Sleep(obsResumePoll)
	}
}

// countObserverLoops counts running background loops of the plain observatory by
// looking for their frame in a full goroutine stack dump.
func countObserverLoops() int {
	var buf bytes.Buffer
	if p := pprof.Lookup("goroutine"); p != nil {
		_ = p.WriteTo(&buf, 2)
	}
	return strings.Count(buf.String(), obsGoroutineMark)
}
