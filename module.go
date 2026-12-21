package caddythrottlelistener

import (
	"fmt"
	"math/rand"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/conduitio/bwlimit"
	"github.com/dustin/go-humanize"
)

func init() {
	caddy.RegisterModule(Listener{})
}

// The `throttle` listener limits the bandwidth of the connection to the
// given values and can inject chaos engineering features like latency and jitter.
type Listener struct {
	// Up is the maximum upload speed. If not set, there is no limit.
	// The value is parsed using the `go-humanize` package and accepts
	// both the SI and the IEC prefixes. Values without units are interpreted
	// as bytes.
	Up string `json:"up,omitempty"`

	// Down is the maximum download speed. If not set, there is no limit.
	// The value is parsed using the `go-humanize` package and accepts
	// both the SI and the IEC prefixes. Values without units are interpreted
	// as bytes.
	Down string `json:"down,omitempty"`

	// Latency adds a fixed delay to the first read/write of each burst
	// of traffic in a direction, rather than to every operation.
	// Accepts duration strings like "10ms", "1s", "500us".
	Latency caddy.Duration `json:"latency,omitempty"`

	// Jitter adds random delay (0 to jitter value) on top of the latency,
	// applied at the same points.
	// Accepts duration strings like "5ms", "100ms", "1s".
	Jitter caddy.Duration `json:"jitter,omitempty"`

	up      bwlimit.Byte
	down    bwlimit.Byte
	latency time.Duration
	jitter  time.Duration
}

// CaddyModule returns the Caddy module information.
func (Listener) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.listeners.throttle",
		New: func() caddy.Module { return new(Listener) },
	}
}

// Provision implements caddy.Provisioner.
func (l *Listener) Provision(caddy.Context) error {
	l.up, l.down = 0, 0
	l.latency, l.jitter = 0, 0

	if up := strings.TrimSpace(l.Up); up != "" {
		u, err := humanize.ParseBytes(l.Up)
		if err != nil {
			return err
		}
		l.up = bwlimit.Byte(u)
	}
	if down := strings.TrimSpace(l.Down); down != "" {
		d, err := humanize.ParseBytes(l.Down)
		if err != nil {
			return err
		}
		l.down = bwlimit.Byte(d)
	}
	if l.Latency < 0 {
		return fmt.Errorf("latency must not be negative: %v", time.Duration(l.Latency))
	}
	if l.Jitter < 0 {
		return fmt.Errorf("jitter must not be negative: %v", time.Duration(l.Jitter))
	}
	l.latency = time.Duration(l.Latency)
	l.jitter = time.Duration(l.Jitter)
	return nil
}

// WrapListener implements caddy.ListenerWrapper.
func (l *Listener) WrapListener(parent net.Listener) net.Listener {
	throttled := bwlimit.NewListener(parent, l.down, l.up)
	if l.latency > 0 || l.jitter > 0 {
		return &chaoticListener{
			Listener: throttled,
			latency:  l.latency,
			jitter:   l.jitter,
		}
	}
	return throttled
}

// chaoticListener wraps a listener to add chaos engineering features
type chaoticListener struct {
	net.Listener
	latency time.Duration
	jitter  time.Duration
}

func (cl *chaoticListener) Accept() (net.Conn, error) {
	conn, err := cl.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &chaoticConn{
		Conn:    conn,
		latency: cl.latency,
		jitter:  cl.jitter,
		closed:  make(chan struct{}),
	}, nil
}

// chaoticConn wraps a connection to inject latency and jitter. Injected
// delays are interrupted by Close and respect the connection deadlines.
type chaoticConn struct {
	net.Conn
	latency time.Duration
	jitter  time.Duration

	closed      chan struct{}
	closeOnce   sync.Once
	read, write direction
}

// burstGap is the idle time in one direction after which the next operation
// is treated as the start of a new burst and is delayed again.
const burstGap = 5 * time.Millisecond

// direction tracks the deadline and last activity of one traffic direction.
// Times are unix nanos; 0 means unset.
type direction struct {
	deadline atomic.Int64
	lastOp   atomic.Int64
}

func (cc *chaoticConn) Read(b []byte) (int, error) {
	if err := cc.addDelay(&cc.read); err != nil {
		return 0, err
	}
	n, err := cc.Conn.Read(b)
	cc.read.lastOp.Store(time.Now().UnixNano())
	return n, err
}

func (cc *chaoticConn) Write(b []byte) (int, error) {
	if err := cc.addDelay(&cc.write); err != nil {
		return 0, err
	}
	n, err := cc.Conn.Write(b)
	cc.write.lastOp.Store(time.Now().UnixNano())
	return n, err
}

func (cc *chaoticConn) Close() error {
	cc.closeOnce.Do(func() { close(cc.closed) })
	return cc.Conn.Close()
}

func (cc *chaoticConn) SetDeadline(t time.Time) error {
	cc.read.deadline.Store(deadlineNanos(t))
	cc.write.deadline.Store(deadlineNanos(t))
	return cc.Conn.SetDeadline(t)
}

func (cc *chaoticConn) SetReadDeadline(t time.Time) error {
	cc.read.deadline.Store(deadlineNanos(t))
	return cc.Conn.SetReadDeadline(t)
}

func (cc *chaoticConn) SetWriteDeadline(t time.Time) error {
	cc.write.deadline.Store(deadlineNanos(t))
	return cc.Conn.SetWriteDeadline(t)
}

func deadlineNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// addDelay sleeps for the latency plus jitter at the start of a burst,
// returning early with an error if the connection is closed or the deadline
// expires first. Operations that closely follow the previous one in the same
// direction are part of the same burst and are not delayed.
func (cc *chaoticConn) addDelay(d *direction) error {
	if last := d.lastOp.Load(); last != 0 && time.Since(time.Unix(0, last)) < burstGap {
		return nil
	}
	totalDelay := cc.latency
	if cc.jitter > 0 {
		totalDelay += time.Duration(rand.Int63n(int64(cc.jitter)))
	}
	if totalDelay <= 0 {
		return nil
	}

	timer := time.NewTimer(totalDelay)
	defer timer.Stop()

	var deadlineC <-chan time.Time
	if dl := d.deadline.Load(); dl != 0 {
		remaining := time.Until(time.Unix(0, dl))
		if remaining <= 0 {
			return os.ErrDeadlineExceeded
		}
		dt := time.NewTimer(remaining)
		defer dt.Stop()
		deadlineC = dt.C
	}

	select {
	case <-timer.C:
		return nil
	case <-deadlineC:
		return os.ErrDeadlineExceeded
	case <-cc.closed:
		return net.ErrClosed
	}
}

// UnmarshalCaddyfile implements caddyfile.Unmarshaler.
func (l *Listener) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	for nesting := d.Nesting(); d.NextBlock(nesting); {
		switch d.Val() {
		case "up":
			if !d.NextArg() {
				return d.ArgErr()
			}
			l.Up = d.Val()
		case "down":
			if !d.NextArg() {
				return d.ArgErr()
			}
			l.Down = d.Val()
		case "latency":
			if !d.NextArg() {
				return d.ArgErr()
			}
			latency, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return d.Errf("invalid latency duration %s: %v", d.Val(), err)
			}
			l.Latency = caddy.Duration(latency)
		case "jitter":
			if !d.NextArg() {
				return d.ArgErr()
			}
			jitter, err := caddy.ParseDuration(d.Val())
			if err != nil {
				return d.Errf("invalid jitter duration %s: %v", d.Val(), err)
			}
			l.Jitter = caddy.Duration(jitter)
		default:
			return d.Errf("unrecognized subdirective %s", d.Val())
		}
	}
	return nil
}

var (
	_ caddy.Module          = (*Listener)(nil)
	_ caddy.Provisioner     = (*Listener)(nil)
	_ caddy.ListenerWrapper = (*Listener)(nil)
	_ caddyfile.Unmarshaler = (*Listener)(nil)
)
