package mqttgate

import (
	"bytes"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

type recordingConn struct {
	net.Conn
	mu      sync.Mutex
	written [][]byte
}

func (c *recordingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.written = append(c.written, append([]byte(nil), b...))
	c.mu.Unlock()
	return len(b), nil
}

func (c *recordingConn) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.written)
}

func publishBytes(t *testing.T, topic string, qos byte, payload []byte) []byte {
	t.Helper()
	p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	p.TopicName, p.Qos, p.Payload = topic, qos, payload
	if qos > 0 {
		p.MessageID = 7
	}
	var buf bytes.Buffer
	if err := p.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestParseQoS0Publish(t *testing.T) {
	large := bytes.Repeat([]byte("x"), 300) // two-byte remaining length
	for _, payload := range [][]byte{nil, []byte("frame"), large} {
		topic, got, ok := parseQoS0Publish(publishBytes(t, "scooters/v/ride_group/up", 0, payload))
		if !ok || topic != "scooters/v/ride_group/up" || !bytes.Equal(got, payload) {
			t.Fatalf("parse(%d bytes) = %q, %d bytes, %v", len(payload), topic, len(got), ok)
		}
	}
	if _, _, ok := parseQoS0Publish(publishBytes(t, "t", 1, []byte("frame"))); ok {
		t.Fatal("QoS 1 publish parsed as QoS 0")
	}
	full := publishBytes(t, "t", 0, []byte("frame"))
	if _, _, ok := parseQoS0Publish(full[:len(full)-1]); ok {
		t.Fatal("truncated packet parsed")
	}
	if _, _, ok := parseQoS0Publish([]byte{0xc0, 0x00}); ok {
		t.Fatal("PINGREQ parsed as publish")
	}
	if _, _, ok := parseQoS0Publish([]byte{0x30, 0xff, 0xff, 0xff, 0xff, 0x7f}); ok {
		t.Fatal("overlong remaining length parsed")
	}
}

func TestGateDropsFrameWhoseAuthorizationLapsed(t *testing.T) {
	gate := New()
	inner := &recordingConn{}
	conn := gate.Wrap(inner)
	frame := publishBytes(t, "up", 0, []byte("position"))

	authorized := true
	gate.Register("up", []byte("position"), func() bool { return authorized })
	authorized = false
	if n, err := conn.Write(frame); err != nil || n != len(frame) {
		t.Fatalf("dropped write = %d, %v", n, err)
	}
	if inner.count() != 0 {
		t.Fatal("frame whose authorization lapsed reached the connection")
	}

	gate.Register("up", []byte("position"), func() bool { return true })
	_, _ = conn.Write(frame)
	if inner.count() != 1 {
		t.Fatal("authorized frame was not written")
	}
	_, _ = conn.Write(frame)
	if inner.count() != 2 {
		t.Fatal("unregistered frame was not written")
	}
}

func TestGateIgnoresQoS1AndReleasedEntries(t *testing.T) {
	gate := New()
	inner := &recordingConn{}
	conn := gate.Wrap(inner)
	gate.Register("up", []byte("stop"), func() bool { return false })
	_, _ = conn.Write(publishBytes(t, "up", 1, []byte("stop")))
	if inner.count() != 1 {
		t.Fatal("QoS 1 frame was gated")
	}
	release := gate.Register("up", []byte("released"), func() bool { return false })
	release()
	_, _ = conn.Write(publishBytes(t, "up", 0, []byte("released")))
	if inner.count() != 2 {
		t.Fatal("released entry still gated its frame")
	}
}

func TestOpenConnectionRejectsUnsupportedScheme(t *testing.T) {
	_, err := dial(mustURL(t, "ws://broker:80"), defaultOptions())
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("ws dial error = %v", err)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func defaultOptions() mqtt.ClientOptions {
	return *mqtt.NewClientOptions()
}
