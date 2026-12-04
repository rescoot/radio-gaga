package ridegroup

import (
	"context"
	"encoding/json"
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
