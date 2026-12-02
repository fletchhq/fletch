package data_test

import (
	"testing"
	"time"

	"github.com/fletchhq/fletch/data"
)

func TestScanTimeLayouts(t *testing.T) {
	want := time.Date(2026, 12, 2, 11, 52, 36, 5418000, time.UTC)
	denver := time.FixedZone("MST", -7*3600)
	cases := []struct {
		src  any
		want time.Time
	}{
		{"2026-12-02 11:52:36.005418+00:00", want},
		{"2026-12-02 04:52:36.005418-07:00", want},
		{"2026-12-02T11:52:36.005418Z", want},
		{"2026-12-02T04:52:36.005418-07:00", want},
		{"2026-12-02 11:52:36.005418 +0000 UTC", want},
		{"2026-12-02 11:52:36.005418 +0000 UTC m=+0.000012345", want},
		{"2026-12-02 04:52:36.005418 -0700 MST", want},
		{[]byte("2026-12-02 11:52:36.005418"), want},
		{"2026-12-02 11:52:36", want.Truncate(time.Second)},
		{"2026-12-02 11:52", want.Truncate(time.Minute)},
		{"2026-12-02", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
		{time.Date(2026, 12, 2, 4, 52, 36, 5418000, denver), want},
	}
	for _, c := range cases {
		got, err := data.ScanTime(c.src)
		if err != nil {
			t.Errorf("ScanTime(%v): %v", c.src, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("ScanTime(%v) = %v, want %v", c.src, got, c.want)
		}
	}
	for _, bad := range []any{"yesterday", int64(5), nil, "2026-13-02"} {
		if _, err := data.ScanTime(bad); err == nil {
			t.Errorf("ScanTime(%v) accepted", bad)
		}
	}
}

func TestTimeAndNullTimeScanAndValue(t *testing.T) {
	var tm data.Time
	if err := tm.Scan("2026-12-02 11:52:36+00:00"); err != nil || tm.Year() != 2026 {
		t.Fatalf("Time.Scan = %v %v", tm, err)
	}
	if err := tm.Scan(nil); err == nil {
		t.Fatal("Time.Scan(nil) accepted")
	}
	if v, err := tm.Value(); err != nil || !v.(time.Time).Equal(tm.Time) {
		t.Fatalf("Time.Value = %v %v", v, err)
	}

	var n data.NullTime
	if err := n.Scan("2026-12-02 11:52:36"); err != nil || !n.Valid || n.Time.Hour() != 11 {
		t.Fatalf("NullTime.Scan = %+v %v", n, err)
	}
	if err := n.Scan(nil); err != nil || n.Valid || !n.Time.IsZero() {
		t.Fatalf("NullTime.Scan(nil) = %+v %v", n, err)
	}
	if v, err := n.Value(); err != nil || v != nil {
		t.Fatalf("invalid NullTime.Value = %v %v", v, err)
	}
	if err := n.Scan("not a time"); err == nil || n.Valid {
		t.Fatalf("NullTime.Scan(bad) = %+v %v", n, err)
	}
}
