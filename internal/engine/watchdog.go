package engine

import (
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// TimeoutCause classifies why an ActivityWatchdog cancelled a CLI run.
type TimeoutCause int32

const (
	TimeoutNone TimeoutCause = iota
	TimeoutWall
	TimeoutIdle
)

// ActivityWatchdog enforces both a maximum wall-clock duration and an inactivity
// (idle) timeout on a streaming CLI subprocess. Any byte read from stdout or written
// to stderr (or an explicit Touch) resets the idle window without lock contention.
type ActivityWatchdog struct {
	ctx        context.Context
	cancel     context.CancelFunc
	idleWindow time.Duration

	lastActive atomic.Int64
	suspended  atomic.Int32
	cause      atomic.Int32
	stopOnce   sync.Once
	done       chan struct{}
}

// NewActivityWatchdog creates and starts a dual-tier timeout watchdog.
// maxTimeout <= 0 disables the wall-clock cap; idleTimeout <= 0 disables the idle check.
func NewActivityWatchdog(parent context.Context, maxTimeout, idleTimeout time.Duration) *ActivityWatchdog {
	if parent == nil {
		parent = context.Background()
	}
	baseCtx, baseCancel := context.WithCancel(parent)
	w := &ActivityWatchdog{
		ctx:        baseCtx,
		cancel:     baseCancel,
		idleWindow: idleTimeout,
		done:       make(chan struct{}),
	}
	w.lastActive.Store(time.Now().UnixNano())

	if maxTimeout > 0 {
		go func() {
			timer := time.NewTimer(maxTimeout)
			defer timer.Stop()
			select {
			case <-w.done:
			case <-baseCtx.Done():
			case <-timer.C:
				if w.cause.CompareAndSwap(int32(TimeoutNone), int32(TimeoutWall)) {
					baseCancel()
				}
			}
		}()
	}

	if idleTimeout > 0 && (maxTimeout <= 0 || idleTimeout < maxTimeout) {
		go func() {
			timer := time.NewTimer(idleTimeout)
			defer timer.Stop()
			for {
				select {
				case <-w.done:
					return
				case <-baseCtx.Done():
					return
				case <-timer.C:
					if w.suspended.Load() > 0 {
						w.Touch()
						timer.Reset(idleTimeout)
						continue
					}
					elapsed := time.Since(time.Unix(0, w.lastActive.Load()))
					if elapsed >= idleTimeout {
						if w.cause.CompareAndSwap(int32(TimeoutNone), int32(TimeoutIdle)) {
							baseCancel()
						}
						return
					}
					rem := idleTimeout - elapsed
					if rem < time.Millisecond {
						rem = time.Millisecond
					}
					timer.Reset(rem)
				}
			}
		}()
	}

	return w
}

// Context returns the watched context to pass to exec.CommandContext.
func (w *ActivityWatchdog) Context() context.Context {
	return w.ctx
}

// Touch records fresh CLI activity, extending the idle window.
func (w *ActivityWatchdog) Touch() {
	if w != nil {
		w.lastActive.Store(time.Now().UnixNano())
	}
}

// SuspendIdle temporarily pauses idle-timeout enforcement while waiting on human
// in-chat approval and returns an idempotent resume callback that resets the idle clock.
func (w *ActivityWatchdog) SuspendIdle() func() {
	if w == nil {
		return func() {}
	}
	w.suspended.Add(1)
	w.Touch()
	var once sync.Once
	return func() {
		once.Do(func() {
			w.Touch()
			w.suspended.Add(-1)
		})
	}
}

// Cause reports whether the watchdog triggered an idle or wall-clock timeout.
func (w *ActivityWatchdog) Cause() TimeoutCause {
	if w == nil {
		return TimeoutNone
	}
	return TimeoutCause(w.cause.Load())
}

// Stop releases watchdog timers and cancels its derived context.
func (w *ActivityWatchdog) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		close(w.done)
		w.cancel()
	})
}

// WrapReader returns an io.Reader that calls Touch whenever bytes are read.
func (w *ActivityWatchdog) WrapReader(r io.Reader) io.Reader {
	if w == nil || r == nil {
		return r
	}
	return &activityReader{r: r, w: w}
}

// WrapWriter returns an io.Writer that calls Touch whenever bytes are written.
func (w *ActivityWatchdog) WrapWriter(dst io.Writer) io.Writer {
	if w == nil || dst == nil {
		return dst
	}
	return &activityWriter{dst: dst, w: w}
}

type activityReader struct {
	r io.Reader
	w *ActivityWatchdog
}

func (a *activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.w.Touch()
	}
	return n, err
}

type activityWriter struct {
	dst io.Writer
	w   *ActivityWatchdog
}

func (a *activityWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		a.w.Touch()
	}
	return a.dst.Write(p)
}

var defaultNonInteractiveEnv = [][2]string{
	{"CI", "true"},
	{"GIT_TERMINAL_PROMPT", "0"},
	{"GCM_INTERACTIVE", "never"},
	{"DEBIAN_FRONTEND", "noninteractive"},
	{"NPM_CONFIG_YES", "true"},
	{"PIP_NO_INPUT", "1"},
}

// MergeEnv merges override KEY=VALUE entries onto base, replacing any prior entry
// with the same key (matching PATH case-insensitively across platforms) so child
// processes never see ambiguous duplicate environment keys.
func MergeEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		out := make([]string, len(base))
		copy(out, base)
		return out
	}
	normKey := func(kv string) string {
		k, _, _ := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if strings.EqualFold(k, "PATH") {
			return "PATH"
		}
		return k
	}
	overrideSet := make(map[string]bool, len(overrides))
	for _, kv := range overrides {
		if k := normKey(kv); k != "" {
			overrideSet[k] = true
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if overrideSet[normKey(kv)] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}

// AppendNonInteractiveEnv appends standard headless environment defaults to env
// without overriding keys already explicitly present in env.
func AppendNonInteractiveEnv(env []string) []string {
	existing := make(map[string]bool, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			existing[strings.ToUpper(strings.TrimSpace(k))] = true
		}
	}
	out := make([]string, len(env), len(env)+len(defaultNonInteractiveEnv))
	copy(out, env)
	for _, pair := range defaultNonInteractiveEnv {
		if !existing[pair[0]] {
			out = append(out, pair[0]+"="+pair[1])
		}
	}
	return out
}
