package app

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"clinic-backend/internal/changes"

	"github.com/gin-gonic/gin"
)

const (
	dingTalkAttemptUnknown = "unknown"
	dingTalkAttemptSuccess = "success"
	dingTalkAttemptFailed  = "failed"

	// dingTalkStatusErrorMaxChars bounds the error kept for the admin page.
	dingTalkStatusErrorMaxChars = 512
)

var (
	errDingTalkTokenAcquireDisabled    = errors.New("dingtalk message delivery is disabled")
	errDingTalkTokenAcquireUnavailable = errors.New("dingtalk token acquisition is unavailable")
)

// DingTalkAttempt is the outcome of the last recorded token or message attempt.
type DingTalkAttempt struct {
	Status      string     `json:"status"`
	AttemptedAt *time.Time `json:"attempted_at"`
	Error       string     `json:"error,omitempty"`
}

// DingTalkStatus is the runtime status of DingTalk message delivery.
type DingTalkStatus struct {
	Enabled bool            `json:"enabled"`
	Token   DingTalkAttempt `json:"token"`
	Message DingTalkAttempt `json:"message"`
}

type dingTalkStatusTracker struct {
	mu       sync.Mutex
	token    DingTalkAttempt
	message  DingTalkAttempt
	onUpdate func()
}

func newDingTalkStatusTracker(onUpdate func()) *dingTalkStatusTracker {
	return &dingTalkStatusTracker{
		token:    unknownDingTalkAttempt(),
		message:  unknownDingTalkAttempt(),
		onUpdate: onUpdate,
	}
}

func unknownDingTalkAttempt() DingTalkAttempt {
	return DingTalkAttempt{Status: dingTalkAttemptUnknown}
}

func (t *dingTalkStatusTracker) RecordTokenAttempt(at time.Time, err error) {
	t.record(&t.token, at, err)
}

func (t *dingTalkStatusTracker) RecordMessageAttempt(at time.Time, err error) {
	t.record(&t.message, at, err)
}

func (t *dingTalkStatusTracker) record(target *DingTalkAttempt, at time.Time, err error) {
	attempt := DingTalkAttempt{
		Status:      dingTalkAttemptSuccess,
		AttemptedAt: &at,
	}
	if err != nil {
		attempt.Status = dingTalkAttemptFailed
		attempt.Error = truncateDingTalkStatusError(err.Error())
	}

	t.mu.Lock()
	*target = attempt
	t.mu.Unlock()
	if t.onUpdate != nil {
		t.onUpdate()
	}
}

func (t *dingTalkStatusTracker) snapshot() (DingTalkAttempt, DingTalkAttempt) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.token, t.message
}

func truncateDingTalkStatusError(value string) string {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) <= dingTalkStatusErrorMaxChars {
		return value
	}
	return string(runes[:dingTalkStatusErrorMaxChars]) + "…"
}

// Status returns the last recorded token and message attempts for the active
// DingTalk configuration.
func (m *dingTalkRuntimeManager) Status() DingTalkStatus {
	status := DingTalkStatus{
		Token:   unknownDingTalkAttempt(),
		Message: unknownDingTalkAttempt(),
	}
	state := m.active.Load()
	if state == nil {
		return status
	}
	status.Enabled = state.config.Enabled
	if state.status != nil {
		status.Token, status.Message = state.status.snapshot()
	}
	return status
}

func (m *dingTalkRuntimeManager) SetSyncService(syncSvc *changes.SyncService) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.syncSvc = syncSvc
}

// AcquireToken forces the active client to acquire a fresh access token and
// replace the cached token used by later sends.
func (m *dingTalkRuntimeManager) AcquireToken(ctx context.Context) error {
	state := m.active.Load()
	if state == nil || !state.config.Enabled {
		return errDingTalkTokenAcquireDisabled
	}
	if state.tokenAcquirer == nil {
		return errDingTalkTokenAcquireUnavailable
	}
	return state.tokenAcquirer.AcquireToken(ctx)
}

func (m *dingTalkRuntimeManager) bumpSync() {
	m.mu.Lock()
	syncSvc := m.syncSvc
	m.mu.Unlock()
	if syncSvc == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), changes.SyncBumpTimeout)
	defer cancel()
	if err := syncSvc.Bump(ctx, changes.SyncGroupDingTalk); err != nil {
		log.Printf("dingtalk status: bump sync counter failed: %v", err)
	}
}

// dingTalkStatusHandler serves the last recorded attempts. Reading it never
// acquires a token or sends a message, and never bumps the sync counter.
func dingTalkStatusHandler(snapshot func() DingTalkStatus) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if snapshot == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "dingtalk status not configured"})
			return
		}
		c.JSON(http.StatusOK, snapshot())
	}
}

// dingTalkTokenAcquireHandler forces a fresh token acquisition for the active
// client. A failed acquisition is recorded in the returned status snapshot.
func dingTalkTokenAcquireHandler(
	acquire func(context.Context) error,
	snapshot func() DingTalkStatus,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if acquire == nil || snapshot == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "dingtalk status not configured"})
			return
		}
		if err := acquire(c.Request.Context()); err != nil {
			if errors.Is(err, errDingTalkTokenAcquireDisabled) {
				c.JSON(http.StatusConflict, gin.H{"error": "dingtalk message delivery is disabled"})
				return
			}
			if errors.Is(err, errDingTalkTokenAcquireUnavailable) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "dingtalk token acquisition is unavailable"})
				return
			}
		}
		c.JSON(http.StatusOK, snapshot())
	}
}
