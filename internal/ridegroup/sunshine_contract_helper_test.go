package ridegroup_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/go-redis/redis/v8"

	"radio-gaga/internal/ridegroup"
)

// TestSunshineContractHelper hosts one real v2 Adapter for Sunshine's
// cross-repository ride-group contract test. It is inert unless
// RIDE_GROUP_CONTRACT_HELPER=1 and speaks JSON lines: stdin carries commands
// ({"op":"connect"}, {"op":"down","payload":...} for an MQTT downlink frame,
// {"op":"ipc","channel":...,"payload":...} for a Redis publication by Qt or
// gpsd); stdout reports {"source":"mqtt","topic":...,"payload":...} for every
// upstream publication and {"source":"redis","channel":...,"payload":...} for
// every frame the adapter publishes to Qt.
func TestSunshineContractHelper(t *testing.T) {
	if os.Getenv("RIDE_GROUP_CONTRACT_HELPER") != "1" {
		t.Skip("driven by Sunshine's ride-group contract test")
	}
	identifier := os.Getenv("RIDE_GROUP_CONTRACT_IDENTIFIER")
	if identifier == "" {
		t.Fatal("RIDE_GROUP_CONTRACT_IDENTIFIER required")
	}
	out := &contractOutput{encoder: json.NewEncoder(os.Stdout)}
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	qt := client.Subscribe(ctx, "ride-group:control", "ride-group:peers")
	defer qt.Close()
	for range 2 {
		if _, err := qt.Receive(ctx); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		for message := range qt.Channel() {
			out.write(map[string]string{"source": "redis", "channel": message.Channel, "payload": message.Payload})
		}
	}()

	adapter, err := ridegroup.NewAdapter(ctx, ridegroup.Config{Enabled: true, Identifier: identifier, ProtocolVersion: 2}, client)
	if err != nil {
		t.Fatal(err)
	}
	adapter.Start()
	defer adapter.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		subscribed := server.PubSubNumSub("ride-group:activity", "gps:tpv", "settings")
		if subscribed["ride-group:activity"] > 0 && subscribed["gps:tpv"] > 0 && subscribed["settings"] > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("adapter never subscribed to Redis")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Subscription is followed by the settings read that makes the adapter ready.
	time.Sleep(200 * time.Millisecond)
	device := &contractMQTT{out: out}
	out.write(map[string]string{"source": "helper", "event": "ready"})

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 64*1024)
	for scanner.Scan() {
		var command struct {
			Op      string `json:"op"`
			Channel string `json:"channel"`
			Payload string `json:"payload"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &command); err != nil {
			t.Fatalf("bad command: %v", err)
		}
		switch command.Op {
		case "connect":
			adapter.OnConnected(device)
		case "down":
			device.deliver([]byte(command.Payload))
		case "ipc":
			if err := client.Publish(ctx, command.Channel, command.Payload).Err(); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unknown command %q", command.Op)
		}
		out.write(map[string]string{"source": "helper", "event": "ack", "op": command.Op})
	}
}

type contractOutput struct {
	mu      sync.Mutex
	encoder *json.Encoder
}

func (o *contractOutput) write(value any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_ = o.encoder.Encode(value)
}

// contractMQTT is an always-connected in-memory MQTT client: publications go
// to stdout and the one downlink subscription receives frames from stdin.
type contractMQTT struct {
	mqtt.Client
	out     *contractOutput
	mu      sync.Mutex
	topic   string
	handler mqtt.MessageHandler
}

func (m *contractMQTT) IsConnected() bool { return true }

func (m *contractMQTT) Subscribe(topic string, _ byte, handler mqtt.MessageHandler) mqtt.Token {
	m.mu.Lock()
	m.topic, m.handler = topic, handler
	m.mu.Unlock()
	return contractToken{}
}

func (m *contractMQTT) Unsubscribe(...string) mqtt.Token { return contractToken{} }

func (m *contractMQTT) Publish(topic string, _ byte, _ bool, payload interface{}) mqtt.Token {
	body, _ := payload.([]byte)
	m.out.write(map[string]string{"source": "mqtt", "topic": topic, "payload": string(body)})
	return contractToken{}
}

func (m *contractMQTT) deliver(payload []byte) {
	m.mu.Lock()
	topic, handler := m.topic, m.handler
	m.mu.Unlock()
	if handler != nil {
		handler(m, &contractMessage{topic: topic, payload: payload})
	}
}

type contractToken struct{}

func (contractToken) Wait() bool                     { return true }
func (contractToken) WaitTimeout(time.Duration) bool { return true }
func (contractToken) Done() <-chan struct{}          { return closedDone }
func (contractToken) Error() error                   { return nil }

var closedDone = func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }()

type contractMessage struct {
	topic   string
	payload []byte
}

func (m *contractMessage) Duplicate() bool   { return false }
func (m *contractMessage) Qos() byte         { return 1 }
func (m *contractMessage) Retained() bool    { return false }
func (m *contractMessage) Topic() string     { return m.topic }
func (m *contractMessage) MessageID() uint16 { return 1 }
func (m *contractMessage) Payload() []byte   { return m.payload }
func (m *contractMessage) Ack()              {}
