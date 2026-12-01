package model

import "time"

// ClinicRecordDingTalkNotification persists one DingTalk status-change
// notification delivery stream for a ticket transition.
type ClinicRecordDingTalkNotification struct {
	ID               uint       `gorm:"primaryKey;autoIncrement;column:id"`
	RecordID         uint       `gorm:"not null;index:idx_record_dingtalk_notification_record;column:record_id"`
	RecordStatus     string     `gorm:"size:32;not null;column:record_status"`
	Reason           string     `gorm:"type:text;not null;default:'';column:reason"`
	RoomTransfer     bool       `gorm:"not null;default:false;column:room_transfer"`
	CausedByEventID  uint64     `gorm:"not null;default:0;column:caused_by_event_id"`
	Status           string     `gorm:"size:16;not null;index:idx_record_dingtalk_notification_due,priority:1;column:status"`
	Attempts         int        `gorm:"not null;default:0;column:attempts"`
	NextAttemptAt    time.Time  `gorm:"not null;index:idx_record_dingtalk_notification_due,priority:2;column:next_attempt_at"`
	LeaseUntil       *time.Time `gorm:"column:lease_until"`
	ClaimToken       string     `gorm:"size:64;not null;default:'';column:claim_token"`
	RequestedEventID *uint64    `gorm:"column:requested_event_id"`
	AttemptEventID   *uint64    `gorm:"column:attempt_event_id"`
	SentAt           *time.Time `gorm:"column:sent_at"`
	LastError        string     `gorm:"type:text;not null;default:'';column:last_error"`
	CreatedAt        time.Time  `gorm:"column:created_at"`
	UpdatedAt        time.Time  `gorm:"column:updated_at"`
}

// TableName overrides GORM's default pluralized table name.
func (ClinicRecordDingTalkNotification) TableName() string {
	return "clinic_record_dingtalk_notification"
}
