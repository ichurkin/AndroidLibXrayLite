package libv2ray

import (
	"fmt"
)

// Pause/resume control for "observatory" and "burstObservatory".
//
// Xray cannot pause the observers by itself: Close() cancels their context for good.
// Pausing therefore relies on SetEnabled/IsEnabled methods added to both observers by
// xray-observatory-pause.patch (apply it to your Xray-Core checkout). Without the patch
// the methods below return an error.
//
// The instance holds a single observatory component, so this controls whichever of
// "observatory" / "burstObservatory" is present in the config.

// observatoryToggler is implemented by the patched observers.
type observatoryToggler interface {
	SetEnabled(enabled bool)
	IsEnabled() bool
}

func (x *CoreController) observatoryToggler() (observatoryToggler, error) {
	inst := x.coreInstance
	if inst == nil {
		return nil, fmt.Errorf("core instance is nil")
	}
	if inst.Observatory == nil {
		return nil, fmt.Errorf("no observatory/burstObservatory in the config")
	}
	t, ok := inst.Observatory.(observatoryToggler)
	if !ok {
		return nil, fmt.Errorf("observatory does not support pause: apply xray-observatory-pause.patch to Xray-Core")
	}
	return t, nil
}

// SetObservatoryEnabled allows (true) or forbids (false) probing by observatory /
// burstObservatory. While forbidden, no probes are sent (so no network activity, e.g.
// during Doze) and the last known results are kept. On enabling, a probe round starts
// immediately so the results are fresh again.
func (x *CoreController) SetObservatoryEnabled(enabled bool) error {
	t, err := x.observatoryToggler()
	if err != nil {
		emitError("observatory", err.Error())
		return err
	}
	if t.IsEnabled() == enabled {
		return nil
	}
	t.SetEnabled(enabled)
	if enabled {
		emitLog(LogLevelInfo, "observatory", "probing enabled")
	} else {
		emitLog(LogLevelInfo, "observatory", "probing paused")
	}
	return nil
}

// IsObservatoryEnabled reports whether observatory / burstObservatory probing is allowed.
func (x *CoreController) IsObservatoryEnabled() (bool, error) {
	t, err := x.observatoryToggler()
	if err != nil {
		return false, err
	}
	return t.IsEnabled(), nil
}
