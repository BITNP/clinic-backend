package testutil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// RuntimeSettingsValues returns a complete external runtime settings fixture.
func RuntimeSettingsValues() map[string]string {
	return map[string]string{
		"SYNC_POLL_INTERVAL":                        "10s",
		"STAFF_VERSION":                             "0",
		"TAGGER_LLM_API_KEY":                        "",
		"TAGGER_LLM_BASE_URL":                       "",
		"TAGGER_LLM_MODEL":                          "",
		"TAGGER_AGENT_POOL_SIZE":                    "4",
		"TAGGER_CONTEXT_TOKENS":                     "32000",
		"TAGGER_TIMEOUT":                            "30s",
		"LLM_MODEL_HEALTH_CHECK_INTERVAL":           "1m",
		"RECORD_ACTION_WINDOW":                      "5m",
		"RECORD_PHOTO_MAX_COUNT":                    "9",
		"RECORD_PHOTO_MAX_SIZE_BYTES":               "10485760",
		"SERVICE_DATE_REMINDER_ENABLED":             "false",
		"SERVICE_DATE_REMINDER_LEAD_TIMES":          "5h,3h",
		"SERVICE_DATE_REMINDER_TEMPLATE":            "[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待审核工单，请及时处理。",
		"SERVICE_DATE_COMPLETION_REMINDER_DELAY":    "30m",
		"SERVICE_DATE_COMPLETION_REMINDER_TEMPLATE": "[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待完成工单，请及时处理。",
		"MESSAGE_GATEWAY_URL":                       "http://message-gateway:8081",
		"MESSAGE_GATEWAY_ACCOUNT":                   "qq",
		"MESSAGE_GATEWAY_ACCOUNT_TOKEN":             "",
		"MESSAGE_GATEWAY_TIMEOUT":                   "5s",
		"DINGTALK_NOTIFY_ENABLED":                   "false",
		"DINGTALK_BASE_URL":                         "",
		"DINGTALK_APP_CODE":                         "",
		"DINGTALK_APP_KEY":                          "",
		"DINGTALK_APP_SECRET":                       "",
		"DINGTALK_TIMEOUT":                          "10s",
		"DINGTALK_REMINDER_LEAD_TIME":               "30m",
		"DINGTALK_REMINDER_POLL_INTERVAL":           "1m",
		"DINGTALK_REDIRECT_ENABLED":                 "false",
		"DINGTALK_REDIRECT_RECEIVER":                "",
		"DINGTALK_NOTIFICATION_TITLE":               "电脑诊所工单状态更新",
		"DINGTALK_NOTIFICATION_HEADER":              "网络开拓者协会",
		"DINGTALK_NOTIFICATION_QQ_ACCOUNT":          "",
		"DINGTALK_TEMPLATE_CONFIRMED":               "【{{.HEDR}}】您的预约已通过，请于{{.DATE}}前往{{.ROOM}}诊室。诊室地址为{{.LOCA}}。若因故无法按时前往，请在电脑义诊平台删除预约。\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_REJECTED":                "【{{.HEDR}}】您于{{.DATE}}的预约被驳回，驳回原因为：\n{{.REAS}}\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_REFERRED":                "【{{.HEDR}}】您于{{.DATE}}的预约建议联系售后进行维修，详细情况说明：\n{{.REAS}}\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_TRANSFER":                "【{{.HEDR}}】您于{{.DATE}}的预约被转送至{{.TRRO}}，请在预约时间前往{{.TRRO}}。诊室地址为{{.TRLO}}。\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_NO_SHOW":                 "【{{.HEDR}}】由于您未在值班时间前往诊所，您于{{.DATE}}的预约已关闭。未到诊所会导致您后{{.BANDU}}无法预约。若您并未未到诊所，请联系{{.QQAC}}进行申诉。\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_NO_SHOW_NO_BAN":          "未到诊所（不启用黑名单）\n【{{.HEDR}}】由于您未在值班时间前往诊所，您于{{.DATE}}的预约已关闭。下次请务必按时前往诊所。\n感谢您对网协工作的理解！",
		"DINGTALK_TEMPLATE_REMINDER":                "【{{.HEDR}}】您预约的位于{{.ROOM}}的值班即将开始，请在{{.DATE}}前往{{.ROOM}}诊室。诊所地址为{{.LOCA}}。",
	}
}

// WriteRuntimeSettingsFile writes values to a temporary external settings file.
func WriteRuntimeSettingsFile(t *testing.T, values map[string]string) string {
	t.Helper()

	data, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		t.Fatalf("marshal runtime settings: %v", err)
	}
	path := filepath.Join(t.TempDir(), "runtime_settings.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write runtime settings: %v", err)
	}
	return path
}
