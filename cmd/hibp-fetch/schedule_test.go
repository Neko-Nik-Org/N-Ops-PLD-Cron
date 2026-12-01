package main

import (
	"testing"
	"time"
)

func TestParseEvery(t *testing.T) {
	cases := map[string]time.Duration{
		"5d":    120 * time.Hour,
		"1w":    168 * time.Hour,
		"12h":   12 * time.Hour,
		"1d12h": 36 * time.Hour,
		"90m":   90 * time.Minute,
		"0.5d":  12 * time.Hour,
		"":      0,
	}
	for in, want := range cases {
		got, err := parseEvery(in)
		if err != nil || got != want {
			t.Errorf("parseEvery(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"5x", "d", "abc", "10s"} {
		if _, err := parseEvery(bad); err == nil {
			t.Errorf("parseEvery(%q) should fail", bad)
		}
	}
}

func TestParseAt(t *testing.T) {
	got, err := parseAt("15:30, 03:00,03:00")
	if err != nil || len(got) != 2 || got[0] != (clock{3, 0}) || got[1] != (clock{15, 30}) {
		t.Fatalf("got %v %v", got, err)
	}
	if _, err := parseAt("25:00"); err == nil {
		t.Fatal("expected error")
	}
}

func TestNextRun(t *testing.T) {
	loc := time.UTC
	d := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, loc) }
	at3 := []clock{{3, 0}}

	tests := []struct {
		name     string
		now      time.Time
		last     time.Time
		haveLast bool
		every    time.Duration
		at       []clock
		want     time.Time
	}{
		{"no dataset -> now", d(1, 10, 0), time.Time{}, false, 120 * time.Hour, at3, d(1, 10, 0)},
		{"every only, not due", d(2, 0, 0), d(1, 3, 0), true, 120 * time.Hour, nil, d(6, 3, 0)},
		{"every only, overdue -> now", d(9, 0, 0), d(1, 3, 0), true, 120 * time.Hour, nil, d(9, 0, 0)},
		{"at only -> today later", d(1, 1, 0), d(1, 0, 0), true, 0, at3, d(1, 3, 0)},
		{"at only -> tomorrow", d(1, 4, 0), d(1, 3, 0), true, 0, at3, d(2, 3, 0)},
		{"every+at, run started late (03:20) still fires day 6 at 03:00",
			d(1, 4, 0), d(1, 3, 20), true, 120 * time.Hour, at3, d(6, 3, 0)},
		{"every+at, overdue -> next slot", d(9, 10, 0), d(1, 3, 0), true, 120 * time.Hour, at3, d(10, 3, 0)},
		{"two slots", d(1, 4, 0), d(1, 3, 0), true, 0, []clock{{3, 0}, {15, 30}}, d(1, 15, 30)},
	}
	// Manifest times are UTC; -at must still be interpreted in local TZ.
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	tests = append(tests, struct {
		name     string
		now      time.Time
		last     time.Time
		haveLast bool
		every    time.Duration
		at       []clock
		want     time.Time
	}{"TZ: last stored in UTC, 03:00 means 03:00 IST",
		time.Date(2026, 12, 1, 11, 0, 0, 0, ist), time.Date(2026, 11, 30, 21, 30, 0, 0, time.UTC), // = 1 Dec 03:00 IST
		true, 120 * time.Hour, at3, time.Date(2026, 12, 6, 3, 0, 0, 0, ist)})

	for _, tc := range tests {
		got := nextRun(tc.now, tc.last, tc.haveLast, tc.every, tc.at)
		if !got.Equal(tc.want) {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
