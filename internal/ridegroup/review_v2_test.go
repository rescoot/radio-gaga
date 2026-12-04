package ridegroup

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type sentFrame struct {
	Type      string  `json:"type"`
	Challenge string  `json:"challenge"`
	SessionID *string `json:"session_id"`
}

func sentFrames(m *mqttFake) []sentFrame {
	m.mu.Lock()
	defer m.mu.Unlock()
	frames := make([]sentFrame, 0, len(m.published))
	for _, r := range m.published {
		var f sentFrame
		_ = json.Unmarshal(r.payload, &f)
		frames = append(frames, f)
	}
	return frames
}

func ipcActivityV2(t *testing.T, seq int64, challenge string, session, member *string) []byte {
	t.Helper()
	data, err := EncodeActivityV2(ActivityV2{Version: 2, Type: v2ActivityType, BootNonce: testBoot, Sequence: seq, Active: true, SessionID: session, MemberID: member, Challenge: challenge})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestV2HelloOncePerConnectionAndActivityKeepsQtChallenge(t *testing.T) {
	r := newTestRedis(t)
	a, err := NewAdapter(context.Background(), Config{Enabled: true, Identifier: "vehicle-1", ProtocolVersion: 2}, r.client)
	if err != nil {
		t.Fatal(err)
	}
	cleanupAdapter(t, a)
	now := time.Now()
	a.clock = func() time.Time { return now }
	a.settingsReady = true
	client := &mqttFake{connected: true}
	a.OnConnected(client)
	a.mu.Lock()
	var probe string
	for challenge := range a.journalProbesV2 {
		probe = challenge
	}
	a.mu.Unlock()
	if probe == "" {
		t.Fatal("connection issued no journal probe")
	}
	a.handleLocalStopSnapshotV2(LocalStopV2{Version: 2, Type: v2LocalStopType, Phase: "idle", JournalRevision: 1, Challenge: probe}, nil)

	challenges := []string{"00000000-0000-4000-8000-000000000031", "00000000-0000-4000-8000-000000000032", "00000000-0000-4000-8000-000000000033"}
	for i, challenge := range challenges {
		setAdapterTestClock(a, &now, now.Add(1100*time.Millisecond))
		a.handleActivityV2(ipcActivityV2(t, int64(i+1), challenge, nil, nil))
		waitFor(t, func() bool { return sentTypeCount(client, v2ActivityType) == i+1 })
	}
	frames := sentFrames(client)
	if len(frames) != 1+len(challenges) || frames[0].Type != v2HelloType {
		t.Fatalf("upstream frames %+v, want one hello then %d activities", frames, len(challenges))
	}
	for _, challenge := range challenges {
		if frames[0].Challenge == challenge {
			t.Fatal("hello reused a Qt activity challenge")
		}
	}
	for i, challenge := range challenges {
		if frames[i+1].Type != v2ActivityType || frames[i+1].Challenge != challenge {
			t.Fatalf("frame %d is %+v, want activity with challenge %s", i+1, frames[i+1], challenge)
		}
	}

	// Without a grant, an activity after half the server's registration lifetime
	// renews the registration with a fresh hello first.
	setAdapterTestClock(a, &now, now.Add(helloRefreshInterval))
	refresh := "00000000-0000-4000-8000-000000000034"
	a.handleActivityV2(ipcActivityV2(t, 4, refresh, nil, nil))
	waitFor(t, func() bool { return sentTypeCount(client, v2ActivityType) == 4 })
	frames = sentFrames(client)
	if len(frames) != 6 || frames[4].Type != v2HelloType || frames[4].Challenge == refresh || frames[5].Challenge != refresh {
		t.Fatalf("registration refresh frames %+v", frames[4:])
	}
}

func preparedQueryInFlight(t *testing.T, a *Adapter, client *mqttFake, operation string) (LocalStopV2, string) {
	t.Helper()
	challenge := issueV2Probe(t, a)
	state := LocalStopV2{Version: 2, Type: v2LocalStopType, OperationID: &operation, JournalRevision: 2, Phase: "prepared", Blocked: true, ExpectedGeneration: int64Pointer(7), Challenge: challenge}
	a.handleLocalStopSnapshotV2(state, nil)
	waitFor(t, func() bool { return sentTypeCount(client, v2StopType) == 1 })
	return state, challenge
}

func stopResultV2(t *testing.T, challenge, operation, outcome string, expected *int64) []byte {
	t.Helper()
	// Plain JSON, as Sunshine sends it; the canonical encoder would validate first.
	data, err := json.Marshal(ControlV2{Version: 2, Type: v2ControlType, ConnectionNonce: testConnection, Action: "status", Challenge: challenge, ServerTimeMS: time.Now().UnixMilli(), Peers: []PeerDescriptor{}, ConsentGeneration: 7, StopOperationID: &operation, StopResult: &outcome, StopExpectedGeneration: expected})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func confirmationProbeIssued(a *Adapter) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, probe := range a.journalProbesV2 {
		if probe.purpose == probeApplyConfirmationV2 {
			return a.pendingQueryV2 != nil
		}
	}
	return false
}

func TestV2StopNotFoundEchoingQueriedFenceLeadsToApply(t *testing.T) {
	operation := "00000000-0000-4000-8000-000000000040"
	for _, tc := range []struct {
		name    string
		echo    *int64
		applies bool
	}{
		{"echoed fence", int64Pointer(7), true},
		{"null fence", nil, true},
		{"different fence", int64Pointer(8), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, client := newV2AdapterTest(t)
			_, challenge := preparedQueryInFlight(t, a, client, operation)
			a.handleControlV2(stopResultV2(t, challenge, operation, "not_found", tc.echo))
			if got := confirmationProbeIssued(a); got != tc.applies {
				t.Fatalf("apply confirmation probe issued = %v, want %v", got, tc.applies)
			}
		})
	}
}

func TestV2ControlPeerDescriptorsHaveExactKeys(t *testing.T) {
	grant, err := EncodeControlV2(v2Grant(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseControlV2(grant); err != nil {
		t.Fatal(err)
	}
	for name, replacement := range map[string]string{
		"extra key":    `"palette_index":1,"colour":"red"}`,
		"missing key":  `"label":"Rider"}`,
		"string index": `"palette_index":"1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			original := `"label":"Rider","palette_index":1}`
			if !strings.Contains(string(grant), original) {
				t.Fatalf("grant fixture changed: %s", grant)
			}
			mutated := strings.Replace(string(grant), original, `"label":"Rider",`+replacement, 1)
			if name == "missing key" {
				mutated = strings.Replace(string(grant), original, replacement, 1)
			}
			if _, err := ParseControlV2([]byte(mutated)); err == nil {
				t.Fatalf("accepted peer descriptor %s", mutated)
			}
		})
	}
}

// Two adapters on one scooter share the Qt journal: Qt answers every probe on
// ride-group:activity, and both adapters receive every answer.
func TestV2ForeignJournalAnswerKeepsStopQueryAndDoesNotPingPong(t *testing.T) {
	operation := "00000000-0000-4000-8000-000000000041"
	journal := LocalStopV2{Version: 2, Type: v2LocalStopType, OperationID: &operation, JournalRevision: 2, Phase: "prepared", Blocked: true, ExpectedGeneration: int64Pointer(7)}
	a, aClient := newV2AdapterTest(t)
	b, _ := newV2AdapterTest(t)
	b.redis = a.redis
	adapters := []*Adapter{a, b}
	for _, adapter := range adapters {
		adapter.redisQueue = make(chan redisPublication, redisEgressQueueSize)
		adapter.redisWorkerOnce.Do(func() {})
	}
	probes := map[*Adapter]int{}
	qt := func() {
		for round := 0; round < 50; round++ {
			answered := false
			for _, adapter := range adapters {
				for drained := false; !drained; {
					select {
					case publication := <-adapter.redisQueue:
						value, err := ParseV2Message(publication.payload)
						probe, ok := value.(LocalStopProbeV2)
						if err != nil || !ok {
							continue
						}
						probes[adapter]++
						answered = true
						answer := journal
						answer.Challenge = probe.Challenge
						payload, err := EncodeLocalStopV2(answer)
						if err != nil {
							t.Fatal(err)
						}
						for _, receiver := range adapters {
							receiver.handleActivityV2(payload)
						}
					default:
						drained = true
					}
				}
			}
			if !answered {
				return
			}
		}
		t.Fatalf("probe ping-pong: %d and %d probes", probes[a], probes[b])
	}

	queryChallenge := issueV2Probe(t, a)
	qt()
	if probes[a] != 1 || probes[b] != 1 {
		t.Fatalf("after one answer: first adapter %d probes, second adapter %d", probes[a], probes[b])
	}
	waitFor(t, func() bool { return sentTypeCount(aClient, v2StopType) == 1 })
	issueV2Probe(t, b)
	qt()
	if probes[a] != 1 || probes[b] != 2 {
		t.Fatalf("probes: first adapter %d, second adapter %d", probes[a], probes[b])
	}
	a.mu.Lock()
	attempt := a.localAttemptsV2[queryChallenge]
	survived := attempt != nil && !attempt.consumed && attempt.mode == "query" && a.pendingQueryV2 != nil
	a.mu.Unlock()
	if !survived {
		t.Fatal("other adapter's probe answer voided the in-flight stop query")
	}
	a.handleControlV2(stopResultV2(t, queryChallenge, operation, "not_found", int64Pointer(7)))
	if !confirmationProbeIssued(a) {
		t.Fatal("not_found for the surviving query did not lead to apply")
	}
}

func subscribeControl(t *testing.T, a *Adapter) func(time.Duration) []ControlV2 {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pubsub := a.redis.Subscribe(ctx, controlChannel)
	t.Cleanup(func() { cancel(); _ = pubsub.Close() })
	if _, err := pubsub.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	return func(wait time.Duration) []ControlV2 {
		var controls []ControlV2
		for {
			receiveCtx, stop := context.WithTimeout(ctx, wait)
			message, err := pubsub.ReceiveMessage(receiveCtx)
			stop()
			if err != nil {
				return controls
			}
			if control, err := ParseControlV2([]byte(message.Payload)); err == nil {
				controls = append(controls, control)
			}
		}
	}
}

func TestV2PeerBurstCannotEvictQueuedClear(t *testing.T) {
	a, _ := newV2AdapterTest(t)
	received := subscribeControl(t, a)
	clear := v2Grant(t)
	clear.Action, clear.LeaseTTLMS, clear.CadenceMS, clear.Peers = "clear", 0, nil, []PeerDescriptor{}
	payload, err := EncodeControlV2(clear)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.queueRedisPublication(controlChannel, []byte("{}"), time.Second)
	a.queueRedisPublication(controlChannel, payload, time.Second)
	for i := 0; i < 2*redisEgressQueueSize; i++ {
		a.queueRedisPublication(peersChannel, []byte(`{"type":"ride_group_peer"}`), time.Second)
	}
	a.mu.Unlock()
	controls := received(300 * time.Millisecond)
	if len(controls) != 1 || controls[0].Action != "clear" {
		t.Fatalf("Redis control deliveries %+v, want the queued clear", controls)
	}
}

func assertClearsGrantV2(t *testing.T, controls []ControlV2, grant ControlV2) {
	t.Helper()
	for _, c := range controls {
		if c.Action != "clear" {
			continue
		}
		if c.ConnectionNonce != grant.ConnectionNonce || !sameStringPtr(c.SessionID, grant.SessionID) || !sameStringPtr(c.MemberID, grant.MemberID) || !sameStringPtr(c.StreamID, grant.StreamID) || c.Revision != grant.Revision || c.TransportEpoch != grant.TransportEpoch || c.ConsentGeneration != grant.ConsentGeneration || c.LeaseTTLMS != 0 || c.CadenceMS != nil || len(c.Peers) != 0 {
			t.Fatalf("clear %+v does not carry the revoked grant's tuple", c)
		}
		return
	}
	t.Fatalf("Qt received no clear for the revoked grant; controls %+v", controls)
}

func TestV2LocalRevocationClearsQtGrant(t *testing.T) {
	for name, revoke := range map[string]func(t *testing.T, a *Adapter, client *mqttFake, now *time.Time){
		"transport loss": func(t *testing.T, a *Adapter, client *mqttFake, _ *time.Time) {
			client.mu.Lock()
			client.connected = false
			client.mu.Unlock()
			a.OnDisconnected(client)
		},
		"blocked veto": func(t *testing.T, a *Adapter, _ *mqttFake, _ *time.Time) {
			ctx := context.Background()
			if err := a.redis.HSet(ctx, "settings", "ride-group.blocked", "1").Err(); err != nil {
				t.Fatal(err)
			}
			if err := a.refreshBlocked(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"grant lease expiry": func(t *testing.T, a *Adapter, _ *mqttFake, now *time.Time) {
			setAdapterTestClock(a, now, now.Add(2500*time.Millisecond))
			a.expireLease()
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, client := newV2AdapterTest(t)
			now := time.Now()
			a.clock = func() time.Time { return now }
			received := subscribeControl(t, a)
			grant := v2Grant(t)
			grant.LeaseTTLMS = 2000
			feedV2Grant(t, a, grant)
			revoke(t, a, client, &now)
			a.mu.Lock()
			held := a.grantV2 != nil
			a.mu.Unlock()
			if held {
				t.Fatal("grant survived revocation")
			}
			assertClearsGrantV2(t, received(300*time.Millisecond), grant)
		})
	}
}

func TestV2LocalClearCannotRevokeNewerGrant(t *testing.T) {
	a, _ := newV2AdapterTest(t)
	received := subscribeControl(t, a)
	feedV2Grant(t, a, v2Grant(t))
	received(100 * time.Millisecond)
	newer := v2Grant(t)
	newer.TransportEpoch, newer.StreamID = 2, strPtr("00000000-0000-4000-8000-000000000042")
	a.mu.Lock()
	a.clearGrantV2Locked()
	a.grantV2 = &newer
	a.mu.Unlock()
	for _, c := range received(300 * time.Millisecond) {
		if c.Action == "clear" {
			t.Fatalf("clear for the older grant reached Qt after a newer grant: %+v", c)
		}
	}
}

func TestV2NullIDActivityRediscoversWithoutReusingOldGrant(t *testing.T) {
	a, client := newV2AdapterTest(t)
	now := time.Now()
	a.clock = func() time.Time { return now }
	grant := v2Grant(t)
	feedV2Grant(t, a, grant)
	setAdapterTestClock(a, &now, now.Add(1100*time.Millisecond))
	discovery := "00000000-0000-4000-8000-000000000043"
	a.handleActivityV2(ipcActivityV2(t, 2, discovery, nil, nil))
	waitFor(t, func() bool { return sentTypeCount(client, v2ActivityType) == 1 })
	frames := sentFrames(client)
	if last := frames[len(frames)-1]; last.Type != v2ActivityType || last.Challenge != discovery || last.SessionID != nil {
		t.Fatalf("rediscovery frame %+v", last)
	}
	a.mu.Lock()
	held := a.grantV2 != nil
	a.mu.Unlock()
	if held {
		t.Fatal("null-ID activity kept the old grant")
	}

	feedV2Grant(t, a, grant)
	a.mu.Lock()
	revived := a.grantV2 != nil
	a.mu.Unlock()
	if revived {
		t.Fatal("grant bound to the old challenge was accepted after rediscovery")
	}
	grant.Challenge = discovery
	feedV2Grant(t, a, grant)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.grantV2 == nil || a.grantActive {
		t.Fatalf("rediscovery grant: held=%v active=%v, want held and inactive until an ID heartbeat", a.grantV2 != nil, a.grantActive)
	}
}
