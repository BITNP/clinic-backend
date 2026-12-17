package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"clinic-backend/internal/changes"
	configservice "clinic-backend/internal/config/service"
	notificationclient "clinic-backend/internal/notification/client"
	recordservice "clinic-backend/internal/record/service"
)

func enabledDingTalkRuntimeSettings() configservice.RuntimeSettings {
	settings := dingTalkRuntimeSettings()
	settings.DingTalk.Enabled = true
	settings.DingTalk.BaseURL = "https://message-center.example"
	settings.DingTalk.AppCode = "clinic"
	settings.DingTalk.AppKey = "app-key"
	settings.DingTalk.AppSecret = "app-secret"
	settings.DingTalk.RedirectEnabled = true
	settings.DingTalk.RedirectReceiver = "dev-user"
	return settings
}

func captureDingTalkRecorder(manager *dingTalkRuntimeManager) func() notificationclient.AttemptRecorder {
	return captureDingTalkSender(manager, &fakeDingTalkStatusSender{})
}

func captureDingTalkSender(
	manager *dingTalkRuntimeManager,
	sender recordservice.DingTalkStatusSender,
) func() notificationclient.AttemptRecorder {
	var recorder notificationclient.AttemptRecorder
	manager.senderFactory = func(cfg notificationclient.Config) (recordservice.DingTalkStatusSender, error) {
		recorder = cfg.Recorder
		return sender, nil
	}
	return func() notificationclient.AttemptRecorder { return recorder }
}

type fakeDingTalkTokenSender struct {
	fakeDingTalkStatusSender
	err   error
	calls int
}

func (f *fakeDingTalkTokenSender) AcquireToken(context.Context) error {
	f.calls++
	return f.err
}

func TestDingTalkRuntimeManagerRecordsStatusAndResetsOnConfigChange(t *testing.T) {
	manager := newDingTalkRuntimeManager(time.UTC)
	recorder := captureDingTalkRecorder(manager)

	if err := manager.Initialize(dingTalkRuntimeSettings()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	status := manager.Status()
	if status.Enabled || status.Token.Status != dingTalkAttemptUnknown || status.Message.Status != dingTalkAttemptUnknown {
		t.Fatalf("disabled status = %+v", status)
	}
	if recorder() != nil {
		t.Fatal("disabled runtime unexpectedly built a sender")
	}

	enabled := enabledDingTalkRuntimeSettings()
	if err := manager.Prepare(enabled); err != nil {
		t.Fatalf("Prepare(enabled) error = %v", err)
	}
	manager.Activate(enabled)
	status = manager.Status()
	if !status.Enabled || status.Token.Status != dingTalkAttemptUnknown || status.Message.Status != dingTalkAttemptUnknown {
		t.Fatalf("enabled status before attempts = %+v", status)
	}
	activeRecorder := recorder()
	if activeRecorder == nil {
		t.Fatal("enabled runtime did not provide an attempt recorder")
	}

	tokenAt := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	messageAt := tokenAt.Add(time.Second)
	activeRecorder.RecordTokenAttempt(tokenAt, nil)
	activeRecorder.RecordMessageAttempt(messageAt, errors.New("delivery failed"))
	status = manager.Status()
	if status.Token.Status != dingTalkAttemptSuccess || status.Token.AttemptedAt == nil || !status.Token.AttemptedAt.Equal(tokenAt) || status.Token.Error != "" {
		t.Fatalf("token status = %+v", status.Token)
	}
	if status.Message.Status != dingTalkAttemptFailed || status.Message.AttemptedAt == nil || !status.Message.AttemptedAt.Equal(messageAt) || status.Message.Error != "delivery failed" {
		t.Fatalf("message status = %+v", status.Message)
	}

	changed := enabled
	changed.DingTalk.RedirectReceiver = "dev-user-two"
	if err := manager.Prepare(changed); err != nil {
		t.Fatalf("Prepare(changed) error = %v", err)
	}
	manager.Activate(changed)
	status = manager.Status()
	if !status.Enabled || status.Token.Status != dingTalkAttemptUnknown || status.Message.Status != dingTalkAttemptUnknown {
		t.Fatalf("status after config change = %+v", status)
	}

	// An in-flight send on the previous client must not overwrite the new state.
	activeRecorder.RecordMessageAttempt(messageAt.Add(time.Second), nil)
	status = manager.Status()
	if status.Message.Status != dingTalkAttemptUnknown {
		t.Fatalf("stale attempt overwrote active status: %+v", status.Message)
	}
}

func TestDingTalkRuntimeManagerTruncatesStatusError(t *testing.T) {
	manager := newDingTalkRuntimeManager(time.UTC)
	recorder := captureDingTalkRecorder(manager)
	enabled := enabledDingTalkRuntimeSettings()
	if err := manager.Initialize(enabled); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	activeRecorder := recorder()
	if activeRecorder == nil {
		t.Fatal("enabled runtime did not provide an attempt recorder")
	}

	activeRecorder.RecordTokenAttempt(time.Now(), errors.New(strings.Repeat("x", dingTalkStatusErrorMaxChars+10)))
	status := manager.Status()
	if status.Token.Error == "" || !strings.HasSuffix(status.Token.Error, "…") {
		t.Fatalf("token error = %q, want truncated error", status.Token.Error)
	}
	if got := len([]rune(status.Token.Error)); got != dingTalkStatusErrorMaxChars+1 {
		t.Fatalf("token error rune length = %d, want %d", got, dingTalkStatusErrorMaxChars+1)
	}
}

func TestDingTalkRuntimeManagerBumpsSyncOnAttemptsAndActivation(t *testing.T) {
	manager := newDingTalkRuntimeManager(time.UTC)
	syncSvc := changes.NewSyncService(newFakeInfraSyncStore())
	manager.SetSyncService(syncSvc)
	recorder := captureDingTalkRecorder(manager)

	enabled := enabledDingTalkRuntimeSettings()
	if err := manager.Initialize(enabled); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	activeRecorder := recorder()
	if activeRecorder == nil {
		t.Fatal("enabled runtime did not provide an attempt recorder")
	}
	if got := dingTalkCounter(t, syncSvc); got != 0 {
		t.Fatalf("dingtalk counter after initialize = %d, want 0", got)
	}

	activeRecorder.RecordTokenAttempt(time.Now(), nil)
	if got := dingTalkCounter(t, syncSvc); got != 1 {
		t.Fatalf("dingtalk counter after token attempt = %d, want 1", got)
	}
	activeRecorder.RecordMessageAttempt(time.Now(), errors.New("delivery failed"))
	if got := dingTalkCounter(t, syncSvc); got != 2 {
		t.Fatalf("dingtalk counter after message attempt = %d, want 2", got)
	}

	changed := enabled
	changed.DingTalk.NotificationTitle = "changed title"
	if err := manager.Prepare(changed); err != nil {
		t.Fatalf("Prepare(changed) error = %v", err)
	}
	manager.Activate(changed)
	if got := dingTalkCounter(t, syncSvc); got != 3 {
		t.Fatalf("dingtalk counter after config activation = %d, want 3", got)
	}
}

func TestDingTalkRuntimeManagerAcquireToken(t *testing.T) {
	disabled := newDingTalkRuntimeManager(time.UTC)
	if err := disabled.Initialize(dingTalkRuntimeSettings()); err != nil {
		t.Fatalf("Initialize(disabled) error = %v", err)
	}
	if err := disabled.AcquireToken(context.Background()); !errors.Is(err, errDingTalkTokenAcquireDisabled) {
		t.Fatalf("disabled AcquireToken() error = %v, want disabled error", err)
	}

	unavailable := newDingTalkRuntimeManager(time.UTC)
	captureDingTalkRecorder(unavailable)
	enabled := enabledDingTalkRuntimeSettings()
	if err := unavailable.Initialize(enabled); err != nil {
		t.Fatalf("Initialize(unavailable) error = %v", err)
	}
	if err := unavailable.AcquireToken(context.Background()); !errors.Is(err, errDingTalkTokenAcquireUnavailable) {
		t.Fatalf("unavailable AcquireToken() error = %v, want unavailable error", err)
	}

	sender := &fakeDingTalkTokenSender{}
	manager := newDingTalkRuntimeManager(time.UTC)
	captureDingTalkSender(manager, sender)
	if err := manager.Initialize(enabled); err != nil {
		t.Fatalf("Initialize(enabled) error = %v", err)
	}
	if err := manager.AcquireToken(context.Background()); err != nil {
		t.Fatalf("AcquireToken() error = %v", err)
	}
	if sender.calls != 1 {
		t.Fatalf("token acquire calls = %d, want 1", sender.calls)
	}

	sender.err = errors.New("token failed")
	if err := manager.AcquireToken(context.Background()); err == nil || err.Error() != "token failed" {
		t.Fatalf("failed AcquireToken() error = %v, want token failed", err)
	}
	if sender.calls != 2 {
		t.Fatalf("token acquire calls = %d, want 2", sender.calls)
	}
}

func dingTalkCounter(t *testing.T, syncSvc *changes.SyncService) int64 {
	t.Helper()
	snapshot, err := syncSvc.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot sync counters: %v", err)
	}
	return snapshot[changes.SyncGroupDingTalk]
}
