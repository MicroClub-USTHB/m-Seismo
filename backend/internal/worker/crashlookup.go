package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/issue"
	"github.com/MicroClub-USTHB/m-Seismo/backend/internal/queue"
)

// crashLookupSchedule is how long after the issue opened the crash is
// looked for again: Crashlytics usually has it within minutes, sometimes
// later. After the last look, the lookup is dropped.
var crashLookupSchedule = []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute}

// crashLookupMaxDeliveries bounds the deliveries of one lookup, failed
// attempts included.
const crashLookupMaxDeliveries = 12

// CrashFollowUp looks for a report's crash again. Implemented by
// Processor.
type CrashFollowUp interface {
	FollowUpCrash(ctx context.Context, id uuid.UUID) error
}

// CrashLookupWorker reads crash lookups and looks for each crash again on
// crashLookupSchedule, until Crashlytics has it.
type CrashLookupWorker struct {
	js          jetstream.JetStream
	proc        CrashFollowUp
	concurrency int

	iter   jetstream.MessagesContext
	cancel context.CancelFunc
	done   chan struct{}
}

func NewCrashLookupWorker(js jetstream.JetStream, proc CrashFollowUp, concurrency int) *CrashLookupWorker {
	return &CrashLookupWorker{js: js, proc: proc, concurrency: max(concurrency, 1)}
}

func (w *CrashLookupWorker) Start(ctx context.Context) error {
	cons, err := queue.CrashLookupConsumer(ctx, w.js, ackWait, w.concurrency)
	if err != nil {
		return err
	}
	iter, err := cons.Messages(jetstream.PullMaxMessages(w.concurrency))
	if err != nil {
		return fmt.Errorf("worker: read %s: %w", queue.ConsumerCrashLookup, err)
	}
	w.iter = iter
	base, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.done = make(chan struct{})
	go w.run(base)
	return nil
}

func (w *CrashLookupWorker) Stop(ctx context.Context) error {
	if w.iter == nil {
		return nil
	}
	w.iter.Stop()
	select {
	case <-w.done:
	case <-ctx.Done():
		w.cancel()
		<-w.done
	}
	w.cancel()
	return nil
}

func (w *CrashLookupWorker) run(ctx context.Context) {
	defer close(w.done)
	var wg sync.WaitGroup
	defer wg.Wait()

	slots := make(chan struct{}, w.concurrency)
	for {
		msg, err := w.iter.Next()
		if errors.Is(err, jetstream.ErrMsgIteratorClosed) {
			return
		}
		if err != nil {
			slog.Warn("worker: read crash lookup", "err", err)
			time.Sleep(time.Second)
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			w.handle(ctx, msg)
		}()
	}
}

// handle waits out the first delay, then looks for the crash on each
// delivery until it is found or the schedule runs out.
func (w *CrashLookupWorker) handle(ctx context.Context, msg jetstream.Msg) {
	var m queue.CrashLookup
	if err := json.Unmarshal(msg.Data(), &m); err != nil {
		slog.Error("worker: dropping unreadable crash lookup", "err", err)
		settle(msg.Term())
		return
	}
	delivery := 1
	if meta, err := msg.Metadata(); err == nil && meta.NumDelivered <= math.MaxInt32 {
		delivery = int(meta.NumDelivered)
	}
	if delivery == 1 {
		// Published right after the issue opened: Crashlytics was just
		// searched.
		settle(msg.NakWithDelay(crashLookupSchedule[0]))
		return
	}
	log := slog.With("report", m.ID, "app", m.AppID, "delivery", delivery)

	ctx, cancel := context.WithTimeout(ctx, processTimeout)
	defer cancel()
	stop := keepAlive(ctx, msg)
	err := w.proc.FollowUpCrash(ctx, m.ID)
	stop()

	var rl *issue.RateLimitError
	switch {
	case err == nil:
		settle(msg.Ack())
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		settle(msg.Nak())
	case delivery >= crashLookupMaxDeliveries:
		log.Warn("worker: giving up on the Crashlytics crash", "err", err)
		settle(msg.Term())
	case errors.Is(err, errCrashStillPending):
		// Looks so far: delivery-1. The next one waits the next step.
		if next := delivery - 1; next < len(crashLookupSchedule) {
			settle(msg.NakWithDelay(crashLookupSchedule[next]))
			return
		}
		log.Info("worker: Crashlytics never had the crash, the issue stays without it")
		settle(msg.Term())
	case errors.As(err, &rl):
		settle(msg.NakWithDelay(rl.Wait))
	default:
		delay := backoff[min(delivery, len(backoff))-1]
		log.Warn("worker: crash lookup failed, trying again later", "wait", delay, "err", err)
		settle(msg.NakWithDelay(delay))
	}
}
