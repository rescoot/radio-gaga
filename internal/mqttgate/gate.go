// Package mqttgate rechecks selected QoS 0 publishes at the moment paho writes
// them to the connection.
//
// paho's Publish hands a packet to its writer goroutine over an unbuffered
// channel and may wait up to WriteTimeout for that hand-off, with no callback
// once it happens. A caller that authorizes a frame and then calls Publish can
// therefore put it on the wire long after the authorization lapsed. The gate
// wraps the network connection so a registered frame is checked again when its
// bytes are written, and silently dropped if the check fails. Dropping is only
// safe for QoS 0, which expects no acknowledgement, so only QoS 0 is gated.
package mqttgate

import (
	"bytes"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"os"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"golang.org/x/net/proxy"
)

// registrationLifetime bounds how long an entry waits for its write. paho gives
// up on a hand-off after WriteTimeout, so anything older was never written.
const registrationLifetime = 2 * time.Minute

type entry struct {
	payload   []byte
	allow     func() bool
	expiresAt time.Time
}

// Gate holds the publishes awaiting a write-time check, keyed by topic.
type Gate struct {
	mu      sync.Mutex
	pending map[string][]*entry
}

func New() *Gate {
	return &Gate{pending: make(map[string][]*entry)}
}

// Register arranges for allow to be consulted when a QoS 0 publish with exactly
// this topic and payload is written. The returned release removes the entry if
// the publish never reached the connection, for example after a timeout.
func (g *Gate) Register(topic string, payload []byte, allow func() bool) (release func()) {
	if g == nil {
		return func() {}
	}
	now := time.Now()
	e := &entry{payload: append([]byte(nil), payload...), allow: allow, expiresAt: now.Add(registrationLifetime)}
	g.mu.Lock()
	g.pruneLocked(now)
	g.pending[topic] = append(g.pending[topic], e)
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.removeLocked(topic, e)
		g.mu.Unlock()
	}
}

func (g *Gate) pruneLocked(now time.Time) {
	for topic, entries := range g.pending {
		kept := entries[:0]
		for _, e := range entries {
			if now.Before(e.expiresAt) {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(g.pending, topic)
		} else {
			g.pending[topic] = kept
		}
	}
}

func (g *Gate) removeLocked(topic string, target *entry) {
	entries := g.pending[topic]
	for i, e := range entries {
		if e == target {
			entries = append(entries[:i], entries[i+1:]...)
			break
		}
	}
	if len(entries) == 0 {
		delete(g.pending, topic)
	} else {
		g.pending[topic] = entries
	}
}

// allowWrite reports whether b may be written. b is one complete MQTT packet:
// paho serializes each packet into a single Write call.
func (g *Gate) allowWrite(b []byte) bool {
	topic, payload, ok := parseQoS0Publish(b)
	if !ok {
		return true
	}
	g.mu.Lock()
	var match *entry
	for _, e := range g.pending[topic] {
		if bytes.Equal(e.payload, payload) {
			match = e
			break
		}
	}
	if match != nil {
		g.removeLocked(topic, match)
	}
	g.mu.Unlock()
	if match == nil {
		return true
	}
	return match.allow()
}

// parseQoS0Publish returns the topic and payload of a QoS 0 PUBLISH packet.
func parseQoS0Publish(b []byte) (string, []byte, bool) {
	if len(b) < 2 || b[0]>>4 != 3 || (b[0]>>1)&3 != 0 {
		return "", nil, false
	}
	remaining, multiplier, i := 0, 1, 1
	for {
		if i >= len(b) || i > 4 {
			return "", nil, false
		}
		remaining += int(b[i]&0x7f) * multiplier
		multiplier *= 128
		i++
		if b[i-1]&0x80 == 0 {
			break
		}
	}
	if len(b)-i != remaining || remaining < 2 {
		return "", nil, false
	}
	topicLen := int(b[i])<<8 | int(b[i+1])
	start := i + 2
	if start+topicLen > len(b) {
		return "", nil, false
	}
	return string(b[start : start+topicLen]), b[start+topicLen:], true
}

type conn struct {
	net.Conn
	gate *Gate
}

func (c *conn) Write(b []byte) (int, error) {
	if !c.gate.allowWrite(b) {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// Wrap returns c with registered publishes checked on write. A nil gate
// returns c unchanged.
func (g *Gate) Wrap(c net.Conn) net.Conn {
	if g == nil {
		return c
	}
	return &conn{Conn: c, gate: g}
}

// OpenConnection returns a paho OpenConnectionFunc that dials like paho's own
// for the tcp and TLS schemes and wraps the connection in the gate. The gate is
// resolved per dial so it may be created after the client options.
func OpenConnection(gate func() *Gate) mqtt.OpenConnectionFunc {
	return func(uri *url.URL, options mqtt.ClientOptions) (net.Conn, error) {
		c, err := dial(uri, options)
		if err != nil {
			return nil, err
		}
		return gate().Wrap(c), nil
	}
}

func dial(uri *url.URL, options mqtt.ClientOptions) (net.Conn, error) {
	dialer := options.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: 30 * time.Second}
	}
	switch uri.Scheme {
	case "mqtt", "tcp":
		return proxy.FromEnvironmentUsing(dialer).Dial("tcp", uri.Host)
	case "ssl", "tls", "mqtts", "mqtt+ssl", "tcps":
		if os.Getenv("all_proxy") == "" {
			return tls.DialWithDialer(dialer, "tcp", uri.Host, options.TLSConfig)
		}
		raw, err := proxy.FromEnvironment().Dial("tcp", uri.Host)
		if err != nil {
			return nil, err
		}
		tlsConn := tls.Client(raw, options.TLSConfig)
		if err := tlsConn.Handshake(); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return nil, errors.New("mqttgate: unsupported broker scheme " + uri.Scheme)
}
