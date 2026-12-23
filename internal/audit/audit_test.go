package audit_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/store"
)

func newLog(t *testing.T) (*audit.Log, *sql.DB, *clock.Fake) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	clk := clock.NewFake(time.Unix(1765000000, 0))
	return audit.New(db, clk), db, clk
}

func rows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	return n
}

func detailOf(n int) map[string]string {
	d := map[string]string{}
	for i := range n {
		d["k"+strconv.Itoa(i)] = "v"
	}
	return d
}

func TestF28_B_recordStoresTheEntryWithTheClocksTime(t *testing.T) {
	l, db, clk := newLog(t)
	err := l.Record(context.Background(), audit.Entry{MemberID: "m1", DeviceID: "d1", Action: "device.revoke",
		Target: "phone", Detail: map[string]string{"count": "2"}})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	var ts int64
	var member, device, action, target, detail string
	if err := db.QueryRow(`SELECT ts, member_id, device_id, action, target, detail FROM audit_log`).
		Scan(&ts, &member, &device, &action, &target, &detail); err != nil {
		t.Fatalf("read the entry: %v", err)
	}
	if ts != clk.Now().UnixMilli() {
		t.Errorf("ts %d, want the clock's %d", ts, clk.Now().UnixMilli())
	}
	if member != "m1" || device != "d1" || action != "device.revoke" || target != "phone" || detail != `{"count":"2"}` {
		t.Errorf("entry (%q, %q, %q, %q, %q) differs from what was recorded", member, device, action, target, detail)
	}
}

func TestF28_B_recordStoresAbsentFieldsAsNullAndEmptyDetail(t *testing.T) {
	l, db, _ := newLog(t)
	if err := l.Record(context.Background(), audit.Entry{Action: "server.update"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	var nulls bool
	var detail string
	if err := db.QueryRow(`SELECT member_id IS NULL AND device_id IS NULL AND target IS NULL, detail FROM audit_log`).
		Scan(&nulls, &detail); err != nil {
		t.Fatalf("read the entry: %v", err)
	}
	if !nulls || detail != "{}" {
		t.Errorf("absent fields null %v, detail %q, want true and {}", nulls, detail)
	}
}

func TestF28_B_recordAcceptsAnEntryAtTheLimits(t *testing.T) {
	l, db, _ := newLog(t)
	d := detailOf(16)
	d["k0"] = strings.Repeat("v", 256)
	if err := l.Record(context.Background(), audit.Entry{Action: "env.set_all", Target: strings.Repeat("t", 512), Detail: d}); err != nil {
		t.Fatalf("Record at the limits: %v", err)
	}
	var target string
	if err := db.QueryRow(`SELECT target FROM audit_log`).Scan(&target); err != nil {
		t.Fatalf("read the entry: %v", err)
	}
	if len(target) != 512 {
		t.Errorf("stored target is %d bytes, want all 512", len(target))
	}
}

func TestF28_B_recordRefusesABadEntryAndNamesTheField(t *testing.T) {
	long := strings.Repeat("x", 513)
	cases := []struct {
		name, field string
		entry       audit.Entry
	}{
		{"empty action", "action", audit.Entry{}},
		{"no dot", "action", audit.Entry{Action: "pair"}},
		{"upper case", "action", audit.Entry{Action: "Device.pair"}},
		{"two dots", "action", audit.Entry{Action: "a.b.c"}},
		{"trailing newline", "action", audit.Entry{Action: "device.pair\n"}},
		{"long target", "target", audit.Entry{Action: "device.pair", Target: long}},
		{"17 detail keys", "detail", audit.Entry{Action: "device.pair", Detail: detailOf(17)}},
		{"long detail value", "detail", audit.Entry{Action: "device.pair", Detail: map[string]string{"k": long[:257]}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, db, _ := newLog(t)
			err := l.Record(context.Background(), c.entry)
			if err == nil {
				t.Fatal("Record accepted the entry, want an error")
			}
			if !strings.Contains(err.Error(), c.field) {
				t.Errorf("error %q does not name the field %q", err, c.field)
			}
			if strings.Contains(err.Error(), "xxxx") {
				t.Error("the error quotes the refused value")
			}
			if n := rows(t, db); n != 0 {
				t.Errorf("%d entries after a refusal, want none", n)
			}
		})
	}
}

func TestF28_B_recordTxCommitsAndRollsBackWithItsTransaction(t *testing.T) {
	l, db, _ := newLog(t)
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer tx.Rollback()
		if err := l.RecordTx(context.Background(), tx, audit.Entry{Action: "device.pair"}); err != nil {
			t.Fatalf("RecordTx: %v", err)
		}
		want := 0
		if commit {
			err, want = tx.Commit(), 1
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatalf("end the transaction: %v", err)
		}
		if n := rows(t, db); n != want {
			t.Errorf("commit %v: %d entries, want %d", commit, n, want)
		}
	}
}

func TestF28_B_recordReportsAFailedWrite(t *testing.T) {
	l, db, _ := newLog(t)
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := l.Record(context.Background(), audit.Entry{Action: "device.pair"}); err == nil {
		t.Error("Record on a closed database succeeded, want an error")
	}
}
