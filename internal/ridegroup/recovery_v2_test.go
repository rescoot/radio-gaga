package ridegroup

import (
	"context"
	"testing"

	"github.com/go-redis/redis/v8"
)

// recoveryHook injects subscription traffic at fixed points of the settings
// reads that completeRedisRecovery performs, so the interleaving is exact.
type recoveryHook struct {
	afterRead  map[int]func()
	beforeRead map[int]func()
	reads      int
}

func (h *recoveryHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if cmd.Name() == "hget" {
		h.reads++
		if f := h.beforeRead[h.reads]; f != nil {
			f()
		}
	}
	return ctx, nil
}

func (h *recoveryHook) AfterProcess(_ context.Context, cmd redis.Cmder) error {
	if cmd.Name() == "hget" {
		if f := h.afterRead[h.reads]; f != nil {
			f()
		}
	}
	return nil
}

func (h *recoveryHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (h *recoveryHook) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

func TestV2JournalAnswerDuringRedisRecoveryIsNotDiscarded(t *testing.T) {
	r := newTestRedis(t)
	a, err := NewAdapter(context.Background(), Config{Enabled: true, Identifier: "vehicle-1", ProtocolVersion: 2}, r.client)
	if err != nil {
		t.Fatal(err)
	}
	cleanupAdapter(t, a)
	a.mqtt, a.connection = &mqttFake{connected: true}, testConnection
	// Hold Redis egress in the queue so the test can answer the probe itself.
	a.redisQueue = make(chan redisPublication, redisEgressQueueSize)
	a.redisWorkerOnce.Do(func() {})

	events := make(chan interface{}, 8)
	hook := &recoveryHook{
		// A settings notification during the first read forces a second pass.
		afterRead: map[int]func(){1: func() {
			events <- &redis.Message{Channel: settingsChannel, Payload: "ride-group.blocked"}
		}},
		// The journal answers the probe issued by the first pass while the second
		// pass is still reading settings.
		beforeRead: map[int]func(){2: func() {
			var publication redisPublication
			select {
			case publication = <-a.redisQueue:
			default:
				t.Fatal("first recovery pass issued no journal probe")
			}
			value, err := ParseV2Message(publication.payload)
			if err != nil {
				t.Fatal(err)
			}
			probe, ok := value.(LocalStopProbeV2)
			if !ok {
				t.Fatalf("unexpected Redis publication %s", publication.payload)
			}
			answer, err := EncodeLocalStopV2(LocalStopV2{Version: 2, Type: v2LocalStopType, Phase: "idle", JournalRevision: 1, Challenge: probe.Challenge})
			if err != nil {
				t.Fatal(err)
			}
			events <- &redis.Message{Channel: activityChannel, Payload: string(answer)}
		}},
	}
	r.client.AddHook(hook)

	if err := a.completeRedisRecovery(events); err != nil {
		t.Fatal(err)
	}
	if hook.reads != 2 {
		t.Fatalf("recovery read settings %d times, want 2", hook.reads)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.journalReady || a.journalStateV2 == nil || a.journalStateV2.Phase != "idle" {
		t.Fatalf("journal answer to the recovery probe was discarded: ready=%v pending probes=%d", a.journalReady, len(a.journalProbesV2))
	}
}
