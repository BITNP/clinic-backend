package service_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"
	"clinic-backend/internal/testutil"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const chatCompletionResponse = `{
	"id": "chatcmpl-test",
	"object": "chat.completion",
	"created": 1700000000,
	"model": "test-model",
	"choices": [
		{
			"index": 0,
			"message": {"role": "assistant", "content": "{\"ok\":true}"},
			"finish_reason": "stop"
		}
	],
	"usage": {"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8}
}`

func chatServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, chatCompletionResponse); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func mustCreateProviderModel(t *testing.T, service *llmservice.Manager, name string, baseURL string) llmmodel.ClinicLLMModel {
	t.Helper()
	created, err := service.CreateModel(llmservice.CreateModelInput{
		Name:    name,
		APIKey:  "key",
		BaseURL: baseURL,
		Model:   "test-model",
	})
	if err != nil {
		t.Fatalf("create model %s: %v", name, err)
	}
	return created
}

func TestHealthOfDefaultsToUnknown(t *testing.T) {
	service, _ := setupPoolDB(t)
	model := mustCreateModel(t, service, "model")

	if got := service.HealthOf(model.ID); got.Status != llmservice.HealthUnknown {
		t.Errorf("status = %q, want unknown", got.Status)
	}
}

func TestCheckModelRecordsUpAndDown(t *testing.T) {
	service, _ := setupPoolDB(t)
	upServer := chatServer(t)
	up := mustCreateProviderModel(t, service, "up", upServer.URL)

	downServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
	}))
	defer downServer.Close()
	down := mustCreateProviderModel(t, service, "down", downServer.URL)

	upHealth, err := service.CheckModel(context.Background(), up.ID)
	if err != nil {
		t.Fatalf("check up model: %v", err)
	}
	if upHealth.Status != llmservice.HealthUp {
		t.Errorf("up status = %q, want up", upHealth.Status)
	}
	if upHealth.CheckedAt == nil {
		t.Error("up checked_at is nil")
	}
	if got := service.HealthOf(up.ID); got.Status != llmservice.HealthUp {
		t.Errorf("stored up status = %q, want up", got.Status)
	}
	stored, err := service.GetModel(up.ID)
	if err != nil {
		t.Fatalf("reload checked model: %v", err)
	}
	if stored.LastCheckedAt == nil {
		t.Error("last_checked_at was not persisted")
	}

	downHealth, err := service.CheckModel(context.Background(), down.ID)
	if err != nil {
		t.Fatalf("check down model: %v", err)
	}
	if downHealth.Status != llmservice.HealthDown {
		t.Errorf("down status = %q, want down", downHealth.Status)
	}
	if !strings.Contains(downHealth.Error, "model provider request") {
		t.Errorf("down error = %q, want provider failure", downHealth.Error)
	}
}

func TestCheckAllRecordsEveryModel(t *testing.T) {
	service, _ := setupPoolDB(t)
	server := chatServer(t)
	first := mustCreateProviderModel(t, service, "first", server.URL)
	second := mustCreateProviderModel(t, service, "second", server.URL)

	service.CheckAll(context.Background())

	snapshot := service.HealthSnapshot()
	for _, model := range []llmmodel.ClinicLLMModel{first, second} {
		health, ok := snapshot[model.ID]
		if !ok {
			t.Fatalf("model %d missing from health snapshot", model.ID)
		}
		if health.Status != llmservice.HealthUp {
			t.Errorf("model %d status = %q, want up", model.ID, health.Status)
		}
	}
}

func TestUpdateModelInvalidatesHealth(t *testing.T) {
	service, _ := setupPoolDB(t)
	server := chatServer(t)
	model := mustCreateProviderModel(t, service, "model", server.URL)

	if _, err := service.CheckModel(context.Background(), model.ID); err != nil {
		t.Fatalf("check model: %v", err)
	}
	if got := service.HealthOf(model.ID); got.Status != llmservice.HealthUp {
		t.Fatalf("status = %q, want up", got.Status)
	}
	checked, err := service.GetModel(model.ID)
	if err != nil {
		t.Fatalf("reload checked model: %v", err)
	}
	if checked.LastCheckedAt == nil {
		t.Fatal("last_checked_at was not persisted")
	}

	if _, err := service.UpdateModel(model.ID, llmservice.UpdateModelInput{
		Name:    "model",
		BaseURL: server.URL,
		Model:   "test-model-2",
	}); err != nil {
		t.Fatalf("update model: %v", err)
	}
	if got := service.HealthOf(model.ID); got.Status != llmservice.HealthUnknown {
		t.Fatalf("status after update = %q, want unknown", got.Status)
	}
	updated, err := service.GetModel(model.ID)
	if err != nil {
		t.Fatalf("reload updated model: %v", err)
	}
	if updated.LastCheckedAt != nil {
		t.Errorf("last_checked_at = %v after update, want cleared", updated.LastCheckedAt)
	}
}

func TestCheckResultAfterEditIsDiscarded(t *testing.T) {
	service, _ := setupPoolDB(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, chatCompletionResponse); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()
	model := mustCreateProviderModel(t, service, "model", server.URL)

	done := make(chan llmservice.Health, 1)
	go func() {
		health, err := service.CheckModel(context.Background(), model.ID)
		if err != nil {
			t.Errorf("check model: %v", err)
		}
		done <- health
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider request did not start")
	}

	if _, err := service.UpdateModel(model.ID, llmservice.UpdateModelInput{
		Name:    "model",
		BaseURL: server.URL,
		Model:   "test-model-2",
	}); err != nil {
		t.Fatalf("update model: %v", err)
	}
	close(release)
	<-done

	if got := service.HealthOf(model.ID); got.Status != llmservice.HealthUnknown {
		t.Fatalf("stale check stored status %q, want unknown", got.Status)
	}
	stored, err := service.GetModel(model.ID)
	if err != nil {
		t.Fatalf("reload model: %v", err)
	}
	if stored.LastCheckedAt != nil {
		t.Errorf("stale check stored last_checked_at %v, want nil", stored.LastCheckedAt)
	}
}

func TestLastCheckedAtPersistsAcrossManagers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := db.AutoMigrate(&llmmodel.ClinicLLMModel{}, &llmmodel.ClinicLLMPolicyItem{}); err != nil {
		t.Fatalf("migrate llm models: %v", err)
	}

	server := chatServer(t)
	first := llmservice.NewManager(testutil.RawDB(t, db))
	model := mustCreateProviderModel(t, first, "primary", server.URL)
	if _, err := first.CheckModel(context.Background(), model.ID); err != nil {
		t.Fatalf("check model: %v", err)
	}
	checked, err := first.GetModel(model.ID)
	if err != nil {
		t.Fatalf("reload model: %v", err)
	}
	if checked.LastCheckedAt == nil {
		t.Fatal("last_checked_at was not persisted")
	}

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql database: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	reopened, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	second := llmservice.NewManager(testutil.RawDB(t, reopened))
	reloaded, err := second.GetModel(model.ID)
	if err != nil {
		t.Fatalf("reload model after restart: %v", err)
	}
	if reloaded.LastCheckedAt == nil {
		t.Fatal("last_checked_at did not survive the restart")
	}
	if got := second.HealthOf(model.ID).Status; got != llmservice.HealthUnknown {
		t.Errorf("status after restart = %q, want unknown", got)
	}
}
