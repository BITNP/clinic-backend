package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"clinic-backend/internal/database"
	"clinic-backend/internal/journal"
	recordmodel "clinic-backend/internal/record/model"
)

const (
	maxTicketNotificationAttempts = 5
	ticketNotificationLease       = 2 * time.Minute
	ticketNotificationMaxBackoff  = 15 * time.Minute
)

// TicketStatusNotificationDelivery claims and delivers persisted DingTalk
// status-change notifications.
type TicketStatusNotificationDelivery struct {
	DB       *database.DB
	Notifier TicketStatusNotifier
	Lease    time.Duration
	Journal  *journal.Service
}

// Claim reserves one due pending notification or expired sending notification.
func (d *TicketStatusNotificationDelivery) Claim(
	ctx context.Context,
	now time.Time,
) (*recordmodel.ClinicRecordDingTalkNotification, error) {
	now = now.UTC()
	token, err := newTicketReminderClaimToken()
	if err != nil {
		return nil, err
	}
	leaseDuration := d.Lease
	if leaseDuration <= 0 {
		leaseDuration = ticketNotificationLease
	}

	var job recordmodel.ClinicRecordDingTalkNotification
	var requestedEventID sql.NullInt64
	var attemptEventID sql.NullInt64
	var sentAt sql.NullTime
	var leaseUntil sql.NullTime
	journaled := false

	err = database.WithTx(ctx, d.DB.DB, func(tx *sql.Tx) error {
		query := "SELECT id, record_id, record_status, reason, room_transfer, caused_by_event_id, status, attempts, next_attempt_at, lease_until, claim_token, requested_event_id, attempt_event_id, sent_at, last_error, created_at, updated_at" +
			" FROM clinic_record_dingtalk_notification" +
			" WHERE (status = $1 AND next_attempt_at <= $2) OR (status = $3 AND lease_until <= $4)" +
			" ORDER BY next_attempt_at, id LIMIT 1"
		if d.DB.Driver == database.DriverPostgres {
			query += " FOR UPDATE SKIP LOCKED"
		}
		if err := tx.QueryRowContext(
			ctx,
			query,
			reminderStatusPending,
			now,
			reminderStatusSending,
			now,
		).Scan(
			&job.ID,
			&job.RecordID,
			&job.RecordStatus,
			&job.Reason,
			&job.RoomTransfer,
			&job.CausedByEventID,
			&job.Status,
			&job.Attempts,
			&job.NextAttemptAt,
			&leaseUntil,
			&job.ClaimToken,
			&requestedEventID,
			&attemptEventID,
			&sentAt,
			&job.LastError,
			&job.CreatedAt,
			&job.UpdatedAt,
		); err != nil {
			return err
		}
		if leaseUntil.Valid {
			t := leaseUntil.Time
			job.LeaseUntil = &t
		}
		if requestedEventID.Valid {
			id := uint64(requestedEventID.Int64)
			job.RequestedEventID = &id
		}
		if attemptEventID.Valid {
			id := uint64(attemptEventID.Int64)
			job.AttemptEventID = &id
		}
		if sentAt.Valid {
			t := sentAt.Time
			job.SentAt = &t
		}

		if job.Attempts >= maxTicketNotificationAttempts {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE clinic_record_dingtalk_notification
				 SET status = $1, lease_until = NULL, claim_token = '', last_error = 'retry limit reached', updated_at = $2
				 WHERE id = $3`,
				reminderStatusCancelled,
				now,
				job.ID,
			); err != nil {
				return fmt.Errorf("cancel exhausted notification %d: %w", job.ID, err)
			}
			if d.Journal != nil {
				operationID, err := journal.NewOperationID()
				if err != nil {
					return fmt.Errorf("prepare dingtalk notification failure journal: %w", err)
				}
				if _, err := journal.InsertTx(ctx, tx, journal.EventInput{
					OccurredAt:      now,
					ActorType:       journal.ActorSystem,
					ActorID:         "dingtalk_notifier",
					Action:          "notification.failed",
					EntityType:      "record",
					EntityID:        recordEntityID(job.RecordID),
					OperationID:     operationID,
					CausedByEventID: job.RequestedEventID,
					Details: map[string]any{
						"version":         1,
						"notification_id": job.ID,
						"kind":            "record_status",
						"channel":         "dingtalk",
						"attempt":         job.Attempts,
						"reason":          "retry_limit_reached",
					},
				}); err != nil {
					return err
				}
				journaled = true
			}
			job.ID = 0
			return nil
		}

		previousStatus := job.Status
		lease := now.Add(leaseDuration)
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE clinic_record_dingtalk_notification
			 SET status = $1, lease_until = $2, claim_token = $3, attempts = attempts + 1, updated_at = $4
			 WHERE id = $5`,
			reminderStatusSending,
			lease,
			token,
			now,
			job.ID,
		); err != nil {
			return fmt.Errorf("claim notification %d: %w", job.ID, err)
		}
		if d.Journal != nil {
			operationID, err := journal.NewOperationID()
			if err != nil {
				return fmt.Errorf("prepare dingtalk notification attempt journal: %w", err)
			}
			reason := "scheduled"
			if previousStatus == reminderStatusSending {
				reason = "lease_expired"
			}
			eventID, err := journal.InsertTx(ctx, tx, journal.EventInput{
				OccurredAt:      now,
				ActorType:       journal.ActorSystem,
				ActorID:         "dingtalk_notifier",
				Action:          "notification.attempt_started",
				EntityType:      "record",
				EntityID:        recordEntityID(job.RecordID),
				OperationID:     operationID,
				CausedByEventID: job.RequestedEventID,
				Details: map[string]any{
					"version":         1,
					"notification_id": job.ID,
					"kind":            "record_status",
					"channel":         "dingtalk",
					"attempt":         job.Attempts + 1,
					"reason":          reason,
				},
			})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(
				ctx,
				"UPDATE clinic_record_dingtalk_notification SET attempt_event_id = $1 WHERE id = $2",
				eventID,
				job.ID,
			); err != nil {
				return fmt.Errorf("link dingtalk notification %d attempt event: %w", job.ID, err)
			}
			job.AttemptEventID = &eventID
			journaled = true
		}

		job.Status = reminderStatusSending
		job.LeaseUntil = &lease
		job.ClaimToken = token
		job.Attempts++
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim dingtalk notification: %w", err)
	}
	if journaled {
		bumpJournalSync(ctx, d.Journal, "dingtalk notification claim")
	}
	if job.ID == 0 {
		return nil, nil
	}
	return &job, nil
}

// Deliver rechecks the ticket state and sends one claimed status notification.
func (d *TicketStatusNotificationDelivery) Deliver(
	ctx context.Context,
	job *recordmodel.ClinicRecordDingTalkNotification,
	now time.Time,
) error {
	now = now.UTC()
	cancelJob := func(reason string) error {
		return d.finish(
			ctx,
			job,
			reminderStatusCancelled,
			time.Time{},
			"",
			"notification.cancelled",
			map[string]any{
				"kind":          "record_status",
				"channel":       "dingtalk",
				"record_status": job.RecordStatus,
				"room_transfer": job.RoomTransfer,
				"reason":        reason,
			},
		)
	}

	if d.Notifier == nil {
		return d.retry(ctx, job, now, fmt.Errorf("dingtalk notifier unavailable"), "notifier_unavailable")
	}
	if availability, ok := d.Notifier.(ticketNotificationAvailability); ok &&
		!availability.NotificationsEnabled() {
		return d.finish(
			ctx,
			job,
			reminderStatusPending,
			now.Add(time.Minute),
			"",
			"notification.retry_scheduled",
			map[string]any{
				"kind":            "record_status",
				"channel":         "dingtalk",
				"reason":          "notifications_disabled",
				"next_attempt_at": now.Add(time.Minute).Format(time.RFC3339Nano),
			},
		)
	}

	var record recordmodel.ClinicRecord
	err := d.DB.QueryRowContext(
		ctx,
		`SELECT id, COALESCE("user", ''), status, appointment_time, room
		 FROM clinic_record
		 WHERE id = $1`,
		job.RecordID,
	).Scan(
		&record.ID,
		&record.User,
		&record.Status,
		&record.AppointmentTime,
		&record.RoomID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return cancelJob("record_missing")
	}
	if err != nil {
		return d.retry(ctx, job, now, fmt.Errorf("load notification record: %w", err), "notification_context_unavailable")
	}
	if record.Status != recordmodel.RecordStatus(job.RecordStatus) {
		return cancelJob("record_status_changed")
	}
	if strings.TrimSpace(record.User) == "" {
		return cancelJob("recipient_address_missing")
	}

	details, err := loadTicketNotificationDetails(ctx, d.DB, record)
	if err != nil {
		return d.retry(ctx, job, now, err, "notification_context_unavailable")
	}

	delivery, err := d.Notifier.Notify(ctx, TicketStatusNotification{
		RecordID:         record.ID,
		User:             record.User,
		Status:           record.Status,
		Reason:           job.Reason,
		RoomName:         details.RoomName,
		RoomAddress:      details.RoomAddress,
		RoomTransfer:     job.RoomTransfer,
		NoShowBanEnabled: details.NoShowBanEnabled,
		BanDurationHours: details.BanDurationHours,
		ServiceStart:     details.ServiceStart,
		ServiceEnd:       details.ServiceEnd,
	})
	if err != nil {
		return d.retry(ctx, job, now, err, "dingtalk_delivery_failed")
	}
	if delivery.Skipped {
		return cancelJob("notification_skipped")
	}

	eventDetails := map[string]any{
		"kind":                "record_status",
		"channel":             "dingtalk",
		"recipient":           map[string]any{"type": "customer"},
		"template_key":        ticketNotificationTemplateKey(record.Status, job.RoomTransfer, details.NoShowBanEnabled),
		"record_status":       string(record.Status),
		"room_transfer":       job.RoomTransfer,
		"no_show_ban_enabled": details.NoShowBanEnabled,
		"confirmation":        "message_center_send_success",
	}
	if delivery.MessageID != "" {
		eventDetails["message_center_msg_id"] = delivery.MessageID
	}
	return d.finish(
		ctx,
		job,
		reminderStatusSent,
		now,
		"",
		"notification.sent",
		eventDetails,
	)
}

func (d *TicketStatusNotificationDelivery) retry(
	ctx context.Context,
	job *recordmodel.ClinicRecordDingTalkNotification,
	now time.Time,
	cause error,
	errorCode string,
) error {
	delay := time.Minute
	for n := 1; n < job.Attempts && delay < ticketNotificationMaxBackoff; n++ {
		delay *= 2
	}
	if delay > ticketNotificationMaxBackoff {
		delay = ticketNotificationMaxBackoff
	}
	next := now.Add(delay)
	status := reminderStatusPending
	eventAction := "notification.retry_scheduled"
	reason := "gateway_delivery_failed"
	if job.Attempts >= maxTicketNotificationAttempts {
		status = reminderStatusCancelled
		eventAction = "notification.failed"
		reason = "retry_limit_reached"
	}
	details := map[string]any{
		"kind":          "record_status",
		"channel":       "dingtalk",
		"record_status": job.RecordStatus,
		"room_transfer": job.RoomTransfer,
		"reason":        reason,
		"error":         map[string]any{"code": errorCode, "message": "The DingTalk status notification did not complete."},
	}
	if status == reminderStatusPending {
		details["next_attempt_at"] = next.UTC().Format(time.RFC3339Nano)
	}
	if err := d.finish(ctx, job, status, next, cause.Error(), eventAction, details); err != nil {
		return err
	}
	return cause
}

func (d *TicketStatusNotificationDelivery) finish(
	ctx context.Context,
	job *recordmodel.ClinicRecordDingTalkNotification,
	status string,
	nextAttemptAt time.Time,
	lastError string,
	eventAction string,
	eventDetails map[string]any,
) error {
	now := time.Now().UTC()
	sets := []string{
		"status = $1",
		"last_error = $2",
		"updated_at = $3",
		"lease_until = NULL",
		"claim_token = ''",
	}
	args := []any{status, lastError, now}
	if !nextAttemptAt.IsZero() {
		args = append(args, nextAttemptAt)
		sets = append(sets, fmt.Sprintf("next_attempt_at = $%d", len(args)))
	}
	if status == reminderStatusSent {
		args = append(args, now)
		sets = append(sets, fmt.Sprintf("sent_at = $%d", len(args)))
	}
	args = append(args, job.ID, reminderStatusSending, job.ClaimToken)
	idPos := len(args) - 2
	query := "UPDATE clinic_record_dingtalk_notification SET " + strings.Join(sets, ", ") +
		fmt.Sprintf(
			" WHERE id = $%d AND status = $%d AND claim_token = $%d",
			idPos,
			idPos+1,
			idPos+2,
		)
	err := database.WithTx(ctx, d.DB.DB, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("finish notification %d: %w", job.ID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("check notification %d update: %w", job.ID, err)
		}
		if affected != 1 {
			return fmt.Errorf("notification %d claim expired", job.ID)
		}
		if d.Journal == nil || eventAction == "" {
			return nil
		}
		operationID, err := journal.NewOperationID()
		if err != nil {
			return fmt.Errorf("prepare dingtalk notification outcome journal: %w", err)
		}
		details := make(map[string]any, len(eventDetails)+4)
		details["version"] = 1
		details["notification_id"] = job.ID
		details["attempt"] = job.Attempts
		for key, value := range eventDetails {
			details[key] = value
		}
		_, err = journal.InsertTx(ctx, tx, journal.EventInput{
			OccurredAt:      now,
			ActorType:       journal.ActorSystem,
			ActorID:         "dingtalk_notifier",
			Action:          eventAction,
			EntityType:      "record",
			EntityID:        recordEntityID(job.RecordID),
			OperationID:     operationID,
			CausedByEventID: job.AttemptEventID,
			Details:         details,
		})
		return err
	})
	if err != nil {
		return err
	}
	if eventAction != "" {
		bumpJournalSync(ctx, d.Journal, "dingtalk notification outcome")
	}
	return nil
}
