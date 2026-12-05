package ridegroup

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"

	"radio-gaga/internal/mqttgate"
)

type gateRecordingConn struct {
	net.Conn
	mu      sync.Mutex
	written int
}

func (c *gateRecordingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.written++
	c.mu.Unlock()
	return len(b), nil
}

// writeAsPaho serializes a recorded publish the way paho's writer does and
// writes it through conn.
func writeAsPaho(t *testing.T, conn net.Conn, record publishRecord) {
	t.Helper()
	p := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
	p.TopicName, p.Qos, p.Payload = record.topic, record.qos, record.payload
	var buf bytes.Buffer
	if err := p.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
}

func TestPositionVetoedDuringPublishHandOffIsDroppedAtWrite(t *testing.T) {
	for _, veto := range []bool{false, true} {
		gate := mqttgate.New()
		client := &firstPublishGateMQTT{mqttFake: &mqttFake{connected: true}, entered: make(chan struct{}), release: make(chan struct{})}
		id, member, stream := testSession, testMember, testStream
		now := time.Now()
		ctx, cancel := context.WithCancel(context.Background())
		a := &Adapter{ctx: ctx, cancel: cancel, config: Config{Enabled: true, Identifier: "vehicle-1", PublishGate: gate}, mqtt: client, connection: testConnection, settingsReady: true, activity: &Activity{Active: true, SessionID: &id, MemberID: &member}, activityAt: now, grant: &Control{SessionID: &id, MemberID: &member, StreamID: &stream, Revision: 1, TransportEpoch: 1}, grantAt: now, grantTTL: 10 * time.Second, grantActive: true, challenges: map[string]time.Time{}, peerStreams: map[string]peerReplayState{}, clock: func() time.Time { return now }}
		cleanupAdapter(t, a)

		a.queueMQTTPublication(mqttPublication{client: client, connection: testConnection, topic: "scooters/vehicle-1/ride_group/up", payload: []byte("position"), expiresAt: now.Add(5 * time.Second), priority: 1, kind: "position", positionSessionID: id, positionMemberID: member, positionStreamID: stream, positionRevision: 1, positionEpoch: 1, positionCapturedAt: now})
		select {
		case <-client.entered:
		case <-time.After(time.Second):
			t.Fatal("worker did not reach Publish")
		}
		if veto {
			a.mu.Lock()
			a.blocked = true
			a.mu.Unlock()
		}
		close(client.release)
		deadline := time.Now().Add(time.Second)
		for {
			client.mu.Lock()
			published := append([]publishRecord(nil), client.published...)
			client.mu.Unlock()
			if len(published) == 1 {
				inner := &gateRecordingConn{}
				writeAsPaho(t, gate.Wrap(inner), published[0])
				if veto && inner.written != 0 {
					t.Fatal("position vetoed while paho held it reached the connection")
				}
				if !veto && inner.written != 1 {
					t.Fatal("authorized position was dropped at write")
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("position was not handed to paho")
			}
			time.Sleep(time.Millisecond)
		}
	}
}
