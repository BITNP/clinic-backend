package app

import (
	"bytes"
	"clinic-backend/internal/database"
	recordservice "clinic-backend/internal/record/service"
	"clinic-backend/internal/storage"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func injectMarkerFailure(t *testing.T, r *applicationDatabase) {
	t.Helper()
	if _, err := r.primary.Exec(`CREATE OR REPLACE FUNCTION reject_runtime_marker() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected commit failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.primary.Exec(`CREATE TRIGGER reject_runtime_marker BEFORE INSERT ON _clinic_applied FOR EACH ROW EXECUTE FUNCTION reject_runtime_marker()`); err != nil {
		t.Fatal(err)
	}
}
func clearMarkerFailure(t *testing.T, r *applicationDatabase) {
	t.Helper()
	if _, err := r.primary.Exec("DROP TRIGGER reject_runtime_marker ON _clinic_applied"); err != nil {
		t.Fatal(err)
	}
}

type recoveryPhotoStorage struct{ objects map[string]bool }

func (s *recoveryPhotoStorage) Put(_ context.Context, key string, _ io.ReadSeeker, _ int64, _ string) (string, error) {
	s.objects[key] = true
	return "test-etag", nil
}
func (s *recoveryPhotoStorage) Get(context.Context, string) (*storage.Object, error) {
	return nil, errors.New("unused")
}
func (s *recoveryPhotoStorage) Delete(_ context.Context, key string) error {
	delete(s.objects, key)
	return nil
}

func TestPhotoObjectsSurviveUncertainCommit(t *testing.T) {
	settings := runtimeFixture(t)
	r := openRuntime(t, settings)
	defer r.Close()
	var recordID uint
	if err := r.raw.QueryRow(`INSERT INTO clinic_record(realname,phone_num,status,appointment_time,question_desc,room) VALUES('test','000','pending',$1,'test',1) RETURNING id`, time.Now().UTC()).Scan(&recordID); err != nil {
		t.Fatal(err)
	}
	if err := r.manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	store := &recoveryPhotoStorage{objects: make(map[string]bool)}
	photos, err := recordservice.NewPhotoService(r.raw, store, 9, 1024)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for _, replace := range []bool{false, true} {
		injectMarkerFailure(t, r)
		upload := recordservice.PhotoUpload{Reader: bytes.NewReader(data), Size: int64(len(data))}
		if replace {
			_, err = photos.Replace(context.Background(), recordID, 1, upload)
		} else {
			_, err = photos.Append(context.Background(), recordID, upload)
		}
		if !errors.Is(err, database.ErrCommitPending) {
			t.Fatalf("expected uncertain photo commit: %v", err)
		}
		clearMarkerFailure(t, r)
		if err := r.manager.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		var key string
		if err := r.raw.QueryRow("SELECT object_key FROM clinic_record_photo WHERE record_id=$1", recordID).Scan(&key); err != nil {
			t.Fatal(err)
		}
		if !store.objects[key] {
			t.Fatal("recovery references a deleted photo object")
		}
	}
}
