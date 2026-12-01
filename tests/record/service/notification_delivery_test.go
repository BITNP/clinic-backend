package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"clinic-backend/internal/journal"
	journalmodel "clinic-backend/internal/journal/model"
	recordmodel "clinic-backend/internal/record/model"
	recordservice "clinic-backend/internal/record/service"
	"clinic-backend/internal/testutil"
)

func TestStatusNotificationPersistsMultipleTransitionsPerTicket(t *testing.T) {
	db := setupAdminRecordTestDB(t)
	room := seedActionRoom(t, db)
	record := seedActionRecord(t, db, recordmodel.RecordStatusPending, room.ID)
	seedTicketNotificationServiceDate(t, db, room.ID, &record)

	notifier := &fakeTicketStatusNotifier{}
	svc := recordservice.NewAdminRecordService(testutil.RawDB(t, db))
	svc.SetTicketStatusNotifier(notifier)

	if _, err := svc.MarkConfirmed(context.Background(), record.ID, 7); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if _, err := svc.MarkNoShow(context.Background(), 7, record.ID); err != nil {
		t.Fatalf("no-show: %v", err)
	}

	var rows []recordmodel.ClinicRecordDingTalkNotification
	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("load notifications: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("notifications = %d, want 2: %+v", len(rows), rows)
	}
	if rows[0].RecordStatus != string(recordmodel.RecordStatusConfirmed) ||
		rows[1].RecordStatus != string(recordmodel.RecordStatusNoShow) {
		t.Fatalf("statuses = %q, %q", rows[0].RecordStatus, rows[1].RecordStatus)
	}

	// Only the second notification matches the current record status (no_show);
	// the earlier confirmed notification is cancelled as stale.
	deliverPendingStatusNotifications(t, db, notifier)
	if len(notifier.notifications) != 1 || notifier.notifications[0].Status != recordmodel.RecordStatusNoShow {
		t.Fatalf("delivered = %+v, want only no_show", notifier.notifications)
	}

	if err := db.Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("reload notifications: %v", err)
	}
	if rows[0].Status != "cancelled" || rows[1].Status != "sent" || rows[1].SentAt == nil {
		t.Fatalf("final rows = %+v", rows)
	}
}

func TestStatusNotificationReclaimsExpiredLeaseAndStopsAtRetryLimit(t *testing.T) {
	db := setupAdminRecordTestDB(t)
	if err := db.AutoMigrate(&journalmodel.Event{}); err != nil {
		t.Fatalf("migrate journal: %v", err)
	}
	room := seedActionRoom(t, db)
	record := seedActionRecord(t, db, recordmodel.RecordStatusPending, room.ID)
	seedTicketNotificationServiceDate(t, db, room.ID, &record)

	notifier := &fakeTicketStatusNotifier{err: errors.New("temporary outage")}
	rawDB := testutil.RawDB(t, db)
	svc := recordservice.NewAdminRecordService(rawDB)
	svc.SetJournalService(journal.NewService(rawDB))
	svc.SetTicketStatusNotifier(notifier)

	if _, err := svc.MarkConfirmed(context.Background(), record.ID, 7); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	delivery := &recordservice.TicketStatusNotificationDelivery{
		DB:       rawDB,
		Notifier: notifier,
		Lease:    time.Minute,
		Journal:  journal.NewService(rawDB),
	}
	now := time.Now().UTC()

	// Claim attempt 1 and let lease expire without calling Deliver.
	job, err := delivery.Claim(context.Background(), now)
	if err != nil || job == nil || job.Attempts != 1 {
		t.Fatalf("first claim = %+v, err = %v", job, err)
	}
	now = now.Add(2 * time.Minute)
	for attempt := 2; attempt <= 5; attempt++ {
		job, err = delivery.Claim(context.Background(), now)
		if err != nil || job == nil || job.Attempts != attempt {
			t.Fatalf("attempt %d claim = %+v, err = %v", attempt, job, err)
		}
		if err := delivery.Deliver(context.Background(), job, now); err == nil {
			t.Fatalf("attempt %d expected error", attempt)
		}
		now = now.Add(20 * time.Minute)
	}

	// Exhausted after 5 attempts: row is cancelled and no longer claimable.
	nextJob, err := delivery.Claim(context.Background(), now)
	if err != nil || nextJob != nil {
		t.Fatalf("expected nil claim after retry limit, got %+v, err = %v", nextJob, err)
	}
	var stored recordmodel.ClinicRecordDingTalkNotification
	if err := db.First(&stored).Error; err != nil {
		t.Fatalf("load notification: %v", err)
	}
	if stored.Status != "cancelled" || stored.Attempts != 5 {
		t.Fatalf("stored = %+v, want cancelled with 5 attempts", stored)
	}
}

func TestStatusNotificationWorkerWakesAndDelivers(t *testing.T) {
	db := setupAdminRecordTestDB(t)
	room := seedActionRoom(t, db)
	record := seedActionRecord(t, db, recordmodel.RecordStatusPending, room.ID)
	seedTicketNotificationServiceDate(t, db, room.ID, &record)

	notifier := &fakeTicketStatusNotifier{}
	rawDB := testutil.RawDB(t, db)
	delivery := &recordservice.TicketStatusNotificationDelivery{
		DB:       rawDB,
		Notifier: notifier,
	}
	worker := recordservice.NewTicketStatusNotificationWorker(delivery)
	worker.PollInterval = time.Hour

	svc := recordservice.NewAdminRecordService(rawDB)
	svc.SetTicketStatusNotifier(notifier)
	svc.SetTicketNotificationWake(worker.Wake)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()

	if _, err := svc.MarkConfirmed(context.Background(), record.ID, 7); err != nil {
		t.Fatalf("confirm: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var stored recordmodel.ClinicRecordDingTalkNotification
		if err := db.First(&stored).Error; err == nil && stored.Status == "sent" {
			cancel()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for worker to deliver woken notification")
}
