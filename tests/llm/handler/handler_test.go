package handler_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"clinic-backend/internal/app"
	authhandler "clinic-backend/internal/auth/handler"
	llmhandler "clinic-backend/internal/llm/handler"
	llmmodel "clinic-backend/internal/llm/model"
	llmservice "clinic-backend/internal/llm/service"
	"clinic-backend/internal/testutil"

	"github.com/gin-gonic/gin"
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

func setupLLMRouter(t *testing.T, role authhandler.StaffRole) (*gin.Engine, *llmservice.Manager) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	db, err := gorm.Open(sqlite.Open(":memory:?_fk=1"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql database: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&llmmodel.ClinicLLMModel{}, &llmmodel.ClinicLLMPolicyItem{}); err != nil {
		t.Fatalf("migrate llm models: %v", err)
	}

	svc := llmservice.NewManager(testutil.RawDB(t, db))
	auth := func(c *gin.Context) {
		if role == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "authentication required"})
			return
		}
		c.Set("staff_role", role)
		c.Next()
	}
	r := app.NewRouter(app.RouterConfig{
		LLMH:      llmhandler.NewHandler(svc),
		AdminAuth: auth,
	})
	return r, svc
}

func doJSON(t *testing.T, r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, request)
	return recorder
}

func decodeModel(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response %q: %v", recorder.Body.String(), err)
	}
	return response
}

func createModelBody(name, apiKey string) string {
	return `{"name":"` + name + `","api_key":"` + apiKey + `","base_url":"https://example.com/v1","model":"` + name + `"}`
}

func TestLLMRoutesRequireSuperAdmin(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleAdmin)
	recorder := doJSON(t, r, http.MethodGet, "/api/admin/llm/pool", "")
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}

	r, _ = setupLLMRouter(t, authhandler.RoleSuperAdmin)
	recorder = doJSON(t, r, http.MethodGet, "/api/admin/llm/pool", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
}

func TestCreateModelHidesAPIKey(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)
	recorder := doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("primary", "secret"))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", recorder.Code, recorder.Body.String())
	}
	created := decodeModel(t, recorder)
	if got, ok := created["api_key"]; ok {
		t.Fatalf("response exposes api_key %v", got)
	}
	if created["api_key_set"] != true {
		t.Errorf("api_key_set = %v, want true", created["api_key_set"])
	}

	pool := doJSON(t, r, http.MethodGet, "/api/admin/llm/pool", "")
	if strings.Contains(pool.Body.String(), "secret") {
		t.Fatalf("pool response exposes the API key: %s", pool.Body.String())
	}
	var response struct {
		Models []struct {
			ReasoningEffort *string `json:"reasoning_effort"`
			ContextWindow   *int    `json:"context_window"`
			TimeoutSeconds  *int    `json:"timeout_seconds"`
		} `json:"models"`
	}
	if err := json.Unmarshal(pool.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode pool: %v", err)
	}
	if len(response.Models) != 1 {
		t.Fatalf("models = %d, want 1", len(response.Models))
	}
	if response.Models[0].ReasoningEffort != nil || response.Models[0].ContextWindow != nil || response.Models[0].TimeoutSeconds != nil {
		t.Errorf("optional fields = %#v, want null", response.Models[0])
	}
}

func TestCreateModelValidation(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)

	invalid := doJSON(t, r, http.MethodPost, "/api/admin/llm/models",
		`{"name":"bad","api_key":"key","base_url":"https://example.com","model":"m","reasoning_effort":"extreme"}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid effort status = %d, want 400", invalid.Code)
	}

	if recorder := doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("primary", "secret")); recorder.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201: %s", recorder.Code, recorder.Body.String())
	}
	duplicate := doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("primary", "secret"))
	if duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", duplicate.Code)
	}
}

func TestUpdateModelKeepsAndClearsAPIKey(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)
	created := decodeModel(t, doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("primary", "secret")))
	id := int(created["id"].(float64))
	path := "/api/admin/llm/models/" + itoa(id)

	kept := decodeModel(t, doJSON(t, r, http.MethodPut, path,
		`{"name":"primary","base_url":"https://example.com/v1","model":"primary-2"}`))
	if kept["api_key_set"] != true {
		t.Fatalf("api_key_set = %v, want true", kept["api_key_set"])
	}
	if kept["model"] != "primary-2" {
		t.Errorf("model = %v, want primary-2", kept["model"])
	}

	cleared := decodeModel(t, doJSON(t, r, http.MethodPut, path,
		`{"name":"primary","api_key":"","base_url":"https://example.com/v1","model":"primary-2"}`))
	if cleared["api_key_set"] != false {
		t.Fatalf("api_key_set = %v, want false", cleared["api_key_set"])
	}
}

func TestPolicyRoundTrip(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)
	first := decodeModel(t, doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("first", "secret")))
	second := decodeModel(t, doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("second", "secret")))
	firstID := int(first["id"].(float64))
	secondID := int(second["id"].(float64))

	recorder := doJSON(t, r, http.MethodPut, "/api/admin/llm/policies/tagger",
		`{"model_ids":[`+itoa(secondID)+`,`+itoa(firstID)+`]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	var policy struct {
		Consumer      string `json:"consumer"`
		ModelIDs      []uint `json:"model_ids"`
		ActiveModelID *uint  `json:"active_model_id"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &policy); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if policy.Consumer != "tagger" || len(policy.ModelIDs) != 2 || policy.ModelIDs[0] != uint(secondID) {
		t.Fatalf("policy = %#v, want tagger [%d %d]", policy, secondID, firstID)
	}
	if policy.ActiveModelID == nil || *policy.ActiveModelID != uint(secondID) {
		t.Errorf("active model = %v, want %d", policy.ActiveModelID, secondID)
	}

	unknown := doJSON(t, r, http.MethodPut, "/api/admin/llm/policies/unknown", `{"model_ids":[]}`)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown consumer status = %d, want 404", unknown.Code)
	}
}

func TestDeleteModelReportsPolicyReference(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)
	created := decodeModel(t, doJSON(t, r, http.MethodPost, "/api/admin/llm/models", createModelBody("primary", "secret")))
	id := int(created["id"].(float64))
	path := "/api/admin/llm/models/" + itoa(id)

	if recorder := doJSON(t, r, http.MethodPut, "/api/admin/llm/policies/tagger", `{"model_ids":[`+itoa(id)+`]}`); recorder.Code != http.StatusOK {
		t.Fatalf("policy status = %d, want 200", recorder.Code)
	}
	inUse := doJSON(t, r, http.MethodDelete, path, "")
	if inUse.Code != http.StatusConflict {
		t.Fatalf("delete in-use status = %d, want 409", inUse.Code)
	}

	if recorder := doJSON(t, r, http.MethodPut, "/api/admin/llm/policies/tagger", `{"model_ids":[]}`); recorder.Code != http.StatusOK {
		t.Fatalf("clear policy status = %d, want 200", recorder.Code)
	}
	if recorder := doJSON(t, r, http.MethodDelete, path, ""); recorder.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", recorder.Code)
	}
}

func TestCheckModelReportsHealth(t *testing.T) {
	r, _ := setupLLMRouter(t, authhandler.RoleSuperAdmin)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, chatCompletionResponse); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	created := decodeModel(t, doJSON(t, r, http.MethodPost, "/api/admin/llm/models",
		`{"name":"live","api_key":"key","base_url":"`+server.URL+`","model":"test-model"}`))
	id := int(created["id"].(float64))

	recorder := doJSON(t, r, http.MethodPost, "/api/admin/llm/models/"+itoa(id)+"/check", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	var health struct {
		Status    string  `json:"status"`
		CheckedAt *string `json:"checked_at"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if health.Status != "up" {
		t.Errorf("status = %q, want up", health.Status)
	}
	if health.CheckedAt == nil {
		t.Error("checked_at is missing")
	}

	pool := doJSON(t, r, http.MethodGet, "/api/admin/llm/pool", "")
	var poolBody struct {
		Models []struct {
			LastCheckedAt *string `json:"last_checked_at"`
		} `json:"models"`
	}
	if err := json.Unmarshal(pool.Body.Bytes(), &poolBody); err != nil {
		t.Fatalf("decode pool: %v", err)
	}
	if len(poolBody.Models) != 1 || poolBody.Models[0].LastCheckedAt == nil {
		t.Fatalf("pool last_checked_at = %#v, want a timestamp", poolBody.Models)
	}

	missing := doJSON(t, r, http.MethodPost, "/api/admin/llm/models/999/check", "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing model status = %d, want 404", missing.Code)
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 10)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}
