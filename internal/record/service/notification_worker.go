package service

import (
	"context"
	"log"
	"time"
)

const (
	notificationClaimTimeout    = 15 * time.Second
	notificationDeliveryTimeout = 30 * time.Second
	notificationBatchSize       = 20
)

// TicketStatusNotificationWorkerConfig is the active schedule read once per cycle.
type TicketStatusNotificationWorkerConfig struct {
	Enabled         bool
	PollInterval    time.Duration
	DeliveryTimeout time.Duration
}

// TicketStatusNotificationWorker claims and delivers persisted DingTalk
// status-change notifications until its context is canceled.
type TicketStatusNotificationWorker struct {
	Delivery        *TicketStatusNotificationDelivery
	Config          func() TicketStatusNotificationWorkerConfig
	PollInterval    time.Duration
	DeliveryTimeout time.Duration
	Now             func() time.Time
	wake            chan struct{}
}

// NewTicketStatusNotificationWorker constructs a worker with an initialized wake channel.
func NewTicketStatusNotificationWorker(delivery *TicketStatusNotificationDelivery) *TicketStatusNotificationWorker {
	return &TicketStatusNotificationWorker{
		Delivery: delivery,
		wake:     make(chan struct{}, 1),
	}
}

// Wake triggers an immediate delivery pass without blocking callers.
func (w *TicketStatusNotificationWorker) Wake() {
	if w == nil || w.wake == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run processes queued status notifications until ctx is canceled.
func (w *TicketStatusNotificationWorker) Run(ctx context.Context) {
	if w.wake == nil {
		w.wake = make(chan struct{}, 1)
	}
	for {
		config := w.currentConfig()
		if config.Enabled {
			w.runOnce(ctx, config)
		}
		interval := config.PollInterval
		if interval <= 0 {
			interval = time.Minute
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-w.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func (w *TicketStatusNotificationWorker) currentConfig() TicketStatusNotificationWorkerConfig {
	if w.Config != nil {
		return w.Config()
	}
	return TicketStatusNotificationWorkerConfig{
		Enabled:         true,
		PollInterval:    w.PollInterval,
		DeliveryTimeout: w.DeliveryTimeout,
	}
}

func (w *TicketStatusNotificationWorker) runOnce(ctx context.Context, config TicketStatusNotificationWorkerConfig) {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	deliveryTimeout := config.DeliveryTimeout
	if deliveryTimeout <= 0 {
		deliveryTimeout = notificationDeliveryTimeout
	}

	for {
		processed := 0
		for range notificationBatchSize {
			if ctx.Err() != nil {
				return
			}
			claimCtx, cancelClaim := context.WithTimeout(ctx, notificationClaimTimeout)
			job, err := w.Delivery.Claim(claimCtx, now())
			cancelClaim()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("dingtalk ticket notification claim: %v", err)
				}
				return
			}
			if job == nil {
				return
			}
			processed++
			deliverCtx, cancelDeliver := context.WithTimeout(ctx, deliveryTimeout)
			err = w.Delivery.Deliver(deliverCtx, job, now())
			cancelDeliver()
			if err != nil && ctx.Err() == nil {
				log.Printf("dingtalk ticket notification %d delivery: %v", job.ID, err)
			}
		}
		if processed < notificationBatchSize {
			return
		}
	}
}
