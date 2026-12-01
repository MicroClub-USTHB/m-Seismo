package queue

import (
	"context"
	"encoding/json"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/testenv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// This test needs a NATS server with JetStream: a container, or the server in
// SEISMO_TEST_NATS_URL (one no backend is running against: its worker's
// consumer would take the messages).
func TestReportAccepted(t *testing.T) {
	url := testenv.NATSURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}

	pub, err := NewJetStream(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	// Creating the stream again must not fail (every instance does it).
	if _, err := NewJetStream(ctx, js); err != nil {
		t.Fatalf("second NewJetStream: %v", err)
	}

	stream, _ := js.Stream(ctx, StreamReports)
	before, _ := stream.Info(ctx)

	msg := ReportAccepted{ID: uuid.New(), AppID: uuid.New()}
	for i := 0; i < 3; i++ {
		if err := pub.ReportAccepted(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}

	after, _ := stream.Info(ctx)
	if got := after.State.Msgs - before.State.Msgs; got != 1 {
		t.Fatalf("stream gained %d messages for one report published 3 times, want 1", got)
	}

	cons, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       "test-" + msg.ID.String(),
		FilterSubject: SubjectReportAccepted,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A work-queue stream accepts one consumer per subject, so a leftover
	// consumer would break the next run and any real worker.
	t.Cleanup(func() {
		if err := stream.DeleteConsumer(context.Background(), cons.CachedInfo().Name); err != nil {
			t.Errorf("delete test consumer: %v", err)
		}
	})
	batch, err := cons.Fetch(100, jetstream.FetchMaxWait(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for m := range batch.Messages() {
		var got ReportAccepted
		if json.Unmarshal(m.Data(), &got) == nil && got == msg {
			found = true
		}
		if err := m.Ack(); err != nil {
			t.Error(err)
		}
	}
	if !found {
		t.Error("published message not received")
	}
}

// Crash lookups share the reports stream with accepted reports: each
// consumer gets only its own subject, and a lookup is published once.
func TestCrashLookupHasItsOwnConsumer(t *testing.T) {
	url := testenv.NATSURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := NewJetStream(ctx, js)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := ReportConsumer(ctx, js, time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	lookups, err := CrashLookupConsumer(ctx, js, time.Minute, 1)
	if err != nil {
		t.Fatalf("a second consumer on another subject must be accepted: %v", err)
	}
	stream, _ := js.Stream(ctx, StreamReports)
	t.Cleanup(func() {
		_ = stream.DeleteConsumer(context.Background(), reports.CachedInfo().Name)
		_ = stream.DeleteConsumer(context.Background(), lookups.CachedInfo().Name)
	})

	msg := CrashLookup{ID: uuid.New(), AppID: uuid.New()}
	for i := 0; i < 2; i++ {
		if err := pub.CrashLookup(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}

	batch, err := lookups.Fetch(10, jetstream.FetchMaxWait(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for m := range batch.Messages() {
		var read CrashLookup
		if json.Unmarshal(m.Data(), &read) == nil && read == msg {
			got++
		}
		_ = m.Ack()
	}
	if got != 1 {
		t.Fatalf("lookup consumer got the lookup %d times, want once", got)
	}

	other, err := reports.Fetch(10, jetstream.FetchMaxWait(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for m := range other.Messages() {
		var read CrashLookup
		if json.Unmarshal(m.Data(), &read) == nil && read == msg {
			t.Fatal("the report consumer must not get crash lookups")
		}
		_ = m.Nak()
	}
}
