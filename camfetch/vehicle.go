package main

// Position and shift state over the system D-Bus (com.tesla.Debug), one
// persistent connection. Ported from michije's Blitzer alerts (vehicle.go, MIT,
// see LICENSE-michije): the car API redacts location for package tokens, so the
// service reads the same D-Bus objects the vehicle UI uses. Read-only.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// The car API redacts location DataValues for package tokens. The service runs
// as root in the package's own cgroup and reads the same D-Bus objects the
// vehicle UI uses. It never writes through this path.
//
// One system-bus connection is opened and kept for the life of the service.
// Starting dbus-send for every value cost a fork/exec per read (5 per second
// while driving).
const (
	debugDest      = "com.tesla.Debug"
	debugPath      = "/Debug"
	sensitivePath  = "/SensitiveDataValues"
	getDataValue   = "com.tesla.Debug.get_data_value"
	getGeoLocation = "com.tesla.SensitiveDataValues.get_LOC_geoLocation"
	callTimeout    = 1500 * time.Millisecond
	maxReplyText   = 16384
)

// busConn is the part of *dbus.Conn the reader uses; tests replace it.
// errBus means the bus itself failed (no connection, dropped, timeout), as
// opposed to a value the service reported as unavailable.
var errBus = errors.New("dbus unavailable")

type busConn interface {
	call(ctx context.Context, path, method string, args ...any) ([]any, error)
	connected() bool
	Close() error
}

type godbusConn struct{ *dbus.Conn }

func (c godbusConn) call(ctx context.Context, path, method string, args ...any) ([]any, error) {
	call := c.Object(debugDest, dbus.ObjectPath(path)).CallWithContext(ctx, method, 0, args...)
	return call.Body, call.Err
}

func (c godbusConn) connected() bool { return c.Connected() }

// dialSystemBus opens a private connection, so a dropped one can be closed
// and replaced. ctx is the service's lifetime: godbus closes the connection
// when it ends. The handshake itself is bounded by timeout.
func dialSystemBus(ctx context.Context, timeout time.Duration) (busConn, error) {
	type result struct {
		conn *dbus.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
		done <- result{conn, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		return godbusConn{r.conn}, nil
	case <-timer.C:
		go func() {
			if r := <-done; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, errors.New("dbus connect timeout")
	}
}

type dbusReader struct {
	dial     func(context.Context, time.Duration) (busConn, error)
	now      func() time.Time
	timeout  time.Duration
	conn     busConn
	failures int
	retryAt  time.Time
}

func newDBusReader() *dbusReader {
	return &dbusReader{dial: dialSystemBus, now: time.Now, timeout: callTimeout}
}

// reconnectDelay is the wait after the n-th failed or dropped connection.
func reconnectDelay(failures int) time.Duration {
	d := time.Second
	for i := 1; i < failures && d < 30*time.Second; i++ {
		d *= 2
	}
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func (d *dbusReader) failed() {
	if d.conn != nil {
		_ = d.conn.Close()
		d.conn = nil
	}
	d.failures++
	d.retryAt = d.now().Add(reconnectDelay(d.failures))
}

func (d *dbusReader) connection(ctx context.Context) (busConn, error) {
	if d.conn != nil {
		if d.conn.connected() {
			return d.conn, nil
		}
		d.failed()
	}
	if d.now().Before(d.retryAt) {
		return nil, errBus
	}
	conn, err := d.dial(ctx, 2*d.timeout)
	if err != nil {
		d.failed()
		return nil, errBus
	}
	d.conn = conn
	return conn, nil
}

func (d *dbusReader) call(ctx context.Context, path, method string, args ...any) ([]any, error) {
	conn, err := d.connection(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	body, err := conn.call(ctx, path, method, args...)
	if err != nil {
		// A method error or a timeout leaves the connection usable; only a
		// closed transport is replaced.
		if !conn.connected() {
			d.failed()
			return nil, errBus
		}
		var reply dbus.Error
		if errors.As(err, &reply) {
			return nil, errors.New("dbus read failed")
		}
		return nil, errBus
	}
	d.failures = 0
	return body, nil
}

// replyText renders a reply value as dbus-send --print-reply=literal shows
// it: strings bare, variants unwrapped, numbers and booleans as text.
func replyText(v any) (string, bool) {
	switch x := v.(type) {
	case dbus.Variant:
		return replyText(x.Value())
	case string:
		return x, len(x) <= maxReplyText
	case bool:
		return strconv.FormatBool(x), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int32, int64, uint32, uint64, int16, uint16, uint8:
		return fmt.Sprint(x), true
	}
	return "", false
}

func (d *dbusReader) dataValue(ctx context.Context, name string) (string, error) {
	body, err := d.call(ctx, debugPath, getDataValue, name)
	if err != nil {
		return "", err
	}
	if len(body) < 2 {
		return "", errors.New("data value unavailable")
	}
	if ok, isBool := body[0].(bool); !isBool || !ok {
		return "", errors.New("data value unavailable")
	}
	text, ok := replyText(body[len(body)-1])
	if !ok {
		return "", errors.New("data value unavailable")
	}
	return strings.TrimSpace(text), nil
}

func parseGeoCoordPart(part string, posChar, negChar byte) (float64, bool) {
	part = strings.TrimSpace(part)
	if len(part) < 2 {
		return 0, false
	}
	dir := part[len(part)-1]
	if dir != posChar && dir != negChar {
		return 0, false
	}
	numText := strings.TrimSpace(part[:len(part)-1])
	if numText == "" {
		return 0, false
	}
	for i := 0; i < len(numText); i++ {
		c := numText[i]
		if !((c >= '0' && c <= '9') || c == '.' || c == '-') {
			return 0, false
		}
	}
	v, err := strconv.ParseFloat(numText, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if dir == negChar {
		v = -v
	}
	return v, true
}

func parseGeoLocation(text string) (float64, float64, bool) {
	search := text
	for {
		open := strings.IndexByte(search, '(')
		if open < 0 {
			return 0, 0, false
		}
		rest := search[open+1:]
		closeIdx := strings.IndexByte(rest, ')')
		if closeIdx < 0 {
			return 0, 0, false
		}
		inner := rest[:closeIdx]
		if comma := strings.IndexByte(inner, ','); comma >= 0 {
			if lat, ok1 := parseGeoCoordPart(inner[:comma], 'N', 'S'); ok1 {
				if lon, ok2 := parseGeoCoordPart(inner[comma+1:], 'E', 'W'); ok2 && validCoordinate(lat, lon) {
					return lat, lon, true
				}
			}
		}
		search = rest
	}
}

func (d *dbusReader) position(ctx context.Context) (float64, float64, error) {
	body, err := d.call(ctx, sensitivePath, getGeoLocation)
	if err != nil {
		return 0, 0, err
	}
	for _, value := range body {
		if text, ok := replyText(value); ok {
			if lat, lon, parsed := parseGeoLocation(text); parsed {
				return lat, lon, nil
			}
		}
	}
	return 0, 0, errors.New("position unavailable")
}

// close releases the bus connection on shutdown.
func (d *dbusReader) close() {
	if d.conn != nil {
		_ = d.conn.Close()
		d.conn = nil
	}
}

// shiftParked reads only VAPI_shiftState.
func (d *dbusReader) shiftParked(ctx context.Context) (bool, error) {
	out, err := d.dataValue(ctx, "VAPI_shiftState")
	if err != nil {
		return false, err
	}
	return strings.EqualFold(out, "P"), nil
}
