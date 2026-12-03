package libv2ray

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/errors"
	xlog "github.com/xtls/xray-core/common/log"
	applog "github.com/xtls/xray-core/app/log"
)

// Static log/error listener.
//
// Usage from Java/Kotlin (gomobile generates a static method on the Libv2ray class):
//
//	Libv2ray.setLogListener(new LogListener() {
//	    public void onLog(int level, String source, String message) { ... }
//	    public void onError(String source, String message) { ... }
//	});
//	Libv2ray.setLogListener(null); // remove
//
// What the listener receives:
//   - OnLog:   the Xray log stream (error log of the core, access log and DNS log),
//     plus informational messages of this library (e.g. the watchdog).
//   - OnError: failures reported by this library itself: recovered panics and
//     failed operations of the watchdog.
//
// The Xray log reaches the listener only if the core log is not "none", i.e. the
// "log" section of the config uses the console (default) or a file path. Console and
// file output keep working exactly as before; the listener is an additional sink.
//
// Delivery is asynchronous: events are put into a bounded queue and delivered from a
// single goroutine, in order, so a slow listener never blocks proxy traffic. If the
// queue is full, new events are dropped (see GetDroppedLogCount). Callbacks come from a
// Go-owned thread, so the listener must be thread-safe, fast, and must not throw.

// Log levels passed to LogListener.OnLog. 1..4 match Xray severities.
const (
	LogLevelError   int32 = 1
	LogLevelWarning int32 = 2
	LogLevelInfo    int32 = 3
	LogLevelDebug   int32 = 4
	LogLevelAccess  int32 = 10 // access log line
	LogLevelDNS     int32 = 11 // DNS log line
)

// LogListener receives logs and errors of the library.
type LogListener interface {
	// OnLog is called for every log line. source is "xray", "access", "dns" or
	// the name of a library component (e.g. "watchdog").
	OnLog(level int32, source string, message string)
	// OnError is called for failures reported by the library itself.
	OnError(source string, message string)
}

type listenerBox struct {
	l LogListener
}

type logEvent struct {
	isError bool
	level   int32
	source  string
	message string
}

const logQueueSize = 2048

var (
	listenerPtr   atomic.Pointer[listenerBox]
	eventQueue    = make(chan logEvent, logQueueSize)
	droppedEvents atomic.Int64
)

// SetLogListener installs (or, with nil, removes) the static log listener.
// It can be called at any time, before or after the core is started.
func SetLogListener(l LogListener) {
	if l == nil {
		listenerPtr.Store(nil)
		return
	}
	listenerPtr.Store(&listenerBox{l: l})
}

// GetDroppedLogCount returns how many events were dropped because the queue was full.
func GetDroppedLogCount() int64 {
	return droppedEvents.Load()
}

func init() {
	go dispatchLoop()

	// Replace the console and file log creators with ones that also feed the listener.
	// This runs after the init() of app/log (imported packages are initialized first),
	// and the creators are looked up when a core instance starts, so it is always active.
	// LogType_None is intentionally left untouched: "none" keeps meaning "no logs".
	_ = applog.RegisterHandlerCreator(applog.LogType_Console,
		func(lt applog.LogType, o applog.HandlerCreatorOptions) (xlog.Handler, error) {
			return &listenerHandler{inner: xlog.NewLogger(xlog.CreateStdoutLogWriter())}, nil
		})
	_ = applog.RegisterHandlerCreator(applog.LogType_File,
		func(lt applog.LogType, o applog.HandlerCreatorOptions) (xlog.Handler, error) {
			w, err := xlog.CreateFileLogWriter(o.Path)
			if err != nil {
				return nil, err
			}
			return &listenerHandler{inner: xlog.NewLogger(w)}, nil
		})
}

func dispatchLoop() {
	for ev := range eventQueue {
		box := listenerPtr.Load()
		if box == nil {
			continue
		}
		deliver(box.l, ev)
	}
}

func deliver(l LogListener, ev logEvent) {
	defer func() { _ = recover() }() // a failing listener must not kill the dispatcher
	if ev.isError {
		l.OnError(ev.source, ev.message)
	} else {
		l.OnLog(ev.level, ev.source, ev.message)
	}
}

func enqueue(ev logEvent) {
	select {
	case eventQueue <- ev:
	default:
		droppedEvents.Add(1)
	}
}

// listenerHandler writes to the original handler (console/file) and forwards to the listener.
type listenerHandler struct {
	inner xlog.Handler
}

// Handle implements log.Handler.
func (h *listenerHandler) Handle(msg xlog.Message) {
	if h.inner != nil {
		h.inner.Handle(msg)
	}
	if listenerPtr.Load() == nil {
		return
	}
	level, source, text := classifyMessage(msg)
	enqueue(logEvent{level: level, source: source, message: text})
}

// Close implements common.Closable so the core can close the underlying writer.
func (h *listenerHandler) Close() error {
	return common.Close(h.inner)
}

func classifyMessage(msg xlog.Message) (level int32, source string, text string) {
	text = msg.String()

	inner := msg
	if w, ok := msg.(*applog.MaskedMsgWrapper); ok { // addresses are masked in text, keep it
		inner = w.Message
	}

	switch m := inner.(type) {
	case *xlog.GeneralMessage:
		// String() is "[Severity] content": drop the prefix, the level is passed separately.
		text = strings.TrimPrefix(text, "["+m.Severity.String()+"] ")
		return int32(m.Severity), "xray", text
	case *xlog.DNSLog:
		return LogLevelDNS, "dns", text
	case *xlog.AccessMessage:
		return LogLevelAccess, "access", text
	default:
		return LogLevelInfo, "xray", text
	}
}

// emitLog reports a log line of a library component. With a listener installed it goes
// to the listener only; without one it falls back to the Xray logger, as before.
func emitLog(level int32, source string, message string) {
	if listenerPtr.Load() != nil {
		enqueue(logEvent{level: level, source: source, message: message})
		return
	}
	ctx := context.Background()
	text := source + ": " + message
	switch level {
	case LogLevelError:
		errors.LogError(ctx, text)
	case LogLevelWarning:
		errors.LogWarning(ctx, text)
	case LogLevelDebug:
		errors.LogDebug(ctx, text)
	default:
		errors.LogInfo(ctx, text)
	}
}

// emitError reports a failure of a library component. With a listener installed it goes
// to OnError only; without one it falls back to the Xray logger at warning level.
func emitError(source string, message string) {
	if listenerPtr.Load() != nil {
		enqueue(logEvent{isError: true, source: source, message: message})
		return
	}
	errors.LogWarning(context.Background(), source+": "+message)
}
