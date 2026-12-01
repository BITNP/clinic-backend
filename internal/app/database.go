package app

import (
	"fmt"

	"clinic-backend/internal/announcement"
	authmodel "clinic-backend/internal/auth/model"
	configmodel "clinic-backend/internal/config/model"
	journalmodel "clinic-backend/internal/journal/model"
	llmmodel "clinic-backend/internal/llm/model"
	recordmodel "clinic-backend/internal/record/model"
	roommodel "clinic-backend/internal/room/model"
	schedulingmodel "clinic-backend/internal/scheduling/model"
	staffmodel "clinic-backend/internal/staff/model"
	taggingmodel "clinic-backend/internal/tagging/model"

	"gorm.io/gorm"
)

// migrateDatabase is shared by the primary and backup at startup. Pending
// journal entries must be recovered before either schema is migrated.
func migrateDatabase(db *gorm.DB) error {
	driver := db.Dialector.Name()
	if err := MigrateBeforeAutoMigrate(db); err != nil {
		return fmt.Errorf("failed to run pre-migration: %w", err)
	}
	if err := db.AutoMigrate(databaseModels()...); err != nil {
		return fmt.Errorf("failed to migrate: %w", err)
	}
	if err := ensureUserTicketBanIndexes(db); err != nil {
		return fmt.Errorf("failed to create user ticket ban indexes: %w", err)
	}
	if err := MigrateAfterAutoMigrate(db); err != nil {
		return fmt.Errorf("failed to run post-migration: %w", err)
	}
	if err := db.Exec(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_unique_tos
		ON clinic_announcement(tag)
		WHERE tag = 'tos'
	`).Error; err != nil {
		return fmt.Errorf("failed to create tos unique index: %w", err)
	}
	boolLiteral := "1"
	if driver == "postgres" {
		boolLiteral = "true"
	}
	if err := db.Exec(fmt.Sprintf(`
		CREATE UNIQUE INDEX IF NOT EXISTS idx_unique_enabled_schedule
		ON clinic_work_schedule(enabled)
		WHERE enabled = %s
	`, boolLiteral)).Error; err != nil {
		return fmt.Errorf("failed to create enabled-schedule unique index: %w", err)
	}

	return nil
}

func databaseModels() []any {
	return []any{
		&announcement.ClinicAnnouncement{},
		&configmodel.ClinicConfigGroup{},
		&configmodel.ClinicConfigItem{},
		&llmmodel.ClinicLLMModel{},
		&llmmodel.ClinicLLMPolicyItem{},
		&journalmodel.Event{},
		&schedulingmodel.ClinicServiceDate{},
		&schedulingmodel.ServiceDateReminder{},
		&roommodel.ClinicCampus{},
		&roommodel.ClinicRoom{},
		&staffmodel.ClinicStaff{},
		&staffmodel.ClinicStaffWorkyear{},
		&recordmodel.ClinicRecord{},
		&recordmodel.ClinicUserTicketBan{},
		&taggingmodel.ClinicRecordTag{},
		&recordmodel.ClinicRecordDevice{},
		&recordmodel.ClinicRecordWorker{},
		&recordmodel.ClinicRecordPhoto{},
		&recordmodel.ClinicRecordArrival{},
		&recordmodel.ClinicRecordRejection{},
		&recordmodel.ClinicRecordReferral{},
		&recordmodel.ClinicRecordDingTalkReminder{},
		&recordmodel.ClinicRecordDingTalkNotification{},
		&authmodel.AuthSession{},
		&schedulingmodel.ClinicWorkSchedule{},
		&schedulingmodel.ClinicWorkScheduleWeekday{},
		&schedulingmodel.ClinicWorkScheduleStaff{},
	}
}

// ensureUserTicketBanIndexes enforces one configured ban per user and scope.
// PostgreSQL permits multiple NULL values in an ordinary unique constraint, so
// global and campus-scoped bans use separate partial unique indexes.
func ensureUserTicketBanIndexes(db *gorm.DB) error {
	statements := []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_ticket_ban_global_user
		 ON clinic_user_ticket_ban(user_id)
		 WHERE campus_id IS NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_ticket_ban_campus_user
		 ON clinic_user_ticket_ban(user_id, campus_id)
		 WHERE campus_id IS NOT NULL`,
	}
	for _, statement := range statements {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}
