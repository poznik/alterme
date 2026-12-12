package store

import (
	"testing"
	"time"
)

func TestAutoSnapshotMigrationAndRetry(t *testing.T) {
	ctx := t.Context()
	s, path := openTemp(t)
	if _, err := s.db.ExecContext(ctx, `
		ALTER TABLE snapshot_settings DROP COLUMN retry_auto_at;
		ALTER TABLE snapshot_settings DROP COLUMN last_auto_error;
		UPDATE snapshot_settings SET last_auto_at = 300;
		INSERT INTO snapshots VALUES ('a','a.tar','auto',1,'fp',100), ('b','b.tar','manual',1,'fp',200);
		PRAGMA user_version = 6;
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	check := func(retrying bool) {
		t.Helper()
		view, err := st.SnapshotSettings(ctx)
		if err != nil || view.LastAutoAt.Unix() != 100 || !view.RetryAutoAt.IsZero() != retrying ||
			(view.LastAutoError != "") != retrying {
			t.Fatalf("snapshot settings = %+v, %v", view, err)
		}
	}
	check(false)
	fail := func() {
		t.Helper()
		if err := st.SetAutoSnapshotRetry(ctx, 3, time.Unix(400, 0), "test failure"); err != nil {
			t.Fatal(err)
		}
	}
	fail()
	if err := st.UpdateSnapshotSettings(ctx, true, 3, 5); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := st.ClearSnapshotRetry(ctx); err != nil {
		t.Fatal(err)
	}
	check(false)
	fail()
	if err := st.UpdateSnapshotSettings(ctx, false, 3, 5); err != nil {
		t.Fatal(err)
	}
	fail()
	check(false)
	if err := st.UpdateSnapshotSettings(ctx, true, 4, 5); err != nil {
		t.Fatal(err)
	}
	fail()
	check(false)
}
