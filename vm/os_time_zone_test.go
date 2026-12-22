package vm

import (
	"context"
	"testing"
	"time"
)

// inZone runs fn with the process's local time zone set to name.
func inZone(t *testing.T, name string, fn func(t *testing.T, p *DefaultOsProvider)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Skipf("time zone unavailable: %v", err)
		}
		old := time.Local
		time.Local = loc
		defer func() { time.Local = old }()
		fn(t, NewDefaultOsProvider())
	})
}

func osTime(t *testing.T, p *DefaultOsProvider, in LuaTimeInput) int64 {
	t.Helper()
	ts, _, err := p.Time(context.Background(), &in)
	if err != nil {
		t.Fatalf("Time(%+v): %v", in, err)
	}
	return ts
}

func localString(ts int64) string {
	return time.Unix(ts, 0).In(time.Local).Format("2006-01-02 15:04:05 -0700")
}

// A wall-clock time the zone skips is moved forward over the gap, on either
// side of UTC and whether or not the jump is a DST change. Moving it backward
// makes a loop that adds an hour or a day to the fields repeat one instant
// forever.
func TestTimeSkippedByTheZoneMovesForward(t *testing.T) {
	for _, tc := range []struct {
		zone string
		in   LuaTimeInput
		want string
	}{
		{"America/New_York", LuaTimeInput{Year: 2024, Month: 3, Day: 10, Hour: 2, Min: 30}, "2024-03-10 03:30:00 -0400"},
		{"America/New_York", LuaTimeInput{Year: 2024, Month: 3, Day: 10, Hour: 1, Min: 60}, "2024-03-10 03:00:00 -0400"},
		{"America/New_York", LuaTimeInput{Year: 2024, Month: 3, Day: 9, Hour: 26}, "2024-03-10 03:00:00 -0400"},
		{"America/Santiago", LuaTimeInput{Year: 2024, Month: 9, Day: 8}, "2024-09-08 01:00:00 -0300"},
		{"Europe/Berlin", LuaTimeInput{Year: 2024, Month: 3, Day: 31, Hour: 2, Min: 30}, "2024-03-31 03:30:00 +0200"},
		{"Australia/Sydney", LuaTimeInput{Year: 2024, Month: 10, Day: 6, Hour: 2, Min: 30}, "2024-10-06 03:30:00 +1100"},
		// Changes of the standard offset, one of them a whole day long.
		{"America/Caracas", LuaTimeInput{Year: 2016, Month: 5, Day: 1, Hour: 2, Min: 45}, "2016-05-01 03:15:00 -0400"},
		{"Pacific/Apia", LuaTimeInput{Year: 2011, Month: 12, Day: 30, Hour: 12}, "2011-12-31 12:00:00 +1400"},
		// isdst picks the offset the fields are read with.
		{"America/New_York", LuaTimeInput{Year: 2024, Month: 3, Day: 10, Hour: 2, Min: 30, HasIsDST: true}, "2024-03-10 03:30:00 -0400"},
		{"America/New_York", LuaTimeInput{Year: 2024, Month: 3, Day: 10, Hour: 2, Min: 30, HasIsDST: true, IsDST: true}, "2024-03-10 01:30:00 -0500"},
	} {
		inZone(t, tc.zone, func(t *testing.T, p *DefaultOsProvider) {
			if got := localString(osTime(t, p, tc.in)); got != tc.want {
				t.Errorf("Time(%+v) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}

	for _, zone := range []string{"America/New_York", "America/Santiago", "America/Caracas", "Europe/Berlin", "Pacific/Apia"} {
		inZone(t, zone, func(t *testing.T, p *DefaultOsProvider) {
			for _, hours := range []int{1, 24} {
				ts := osTime(t, p, LuaTimeInput{Year: 2010, Month: 1, Day: 1})
				for stop := ts + 8*365*86400; ts < stop; {
					d := p.DateTable(context.Background(), ts, false)
					next := osTime(t, p, LuaTimeInput{Year: d.Year, Month: d.Month, Day: d.Day, Hour: d.Hour + hours})
					if next <= ts {
						t.Fatalf("adding %d hours to %s went to %s", hours, localString(ts), localString(next))
					}
					ts = next
				}
			}
		})
	}
}

// os.time(os.date("*t", x)) is x, also in a year whose standard offset changed.
// (Only the hour a zone repeats without changing isdst is truly ambiguous.)
func TestTimeInvertsDateTable(t *testing.T) {
	for _, zone := range []string{
		"Asia/Almaty", "Europe/Moscow", "Europe/Volgograd", "Europe/Istanbul",
		"America/Caracas", "Africa/Casablanca", "America/New_York", "Europe/London",
	} {
		inZone(t, zone, func(t *testing.T, p *DefaultOsProvider) {
			for x := int64(1262304000); x < 1767225600; x += 6 * 3600 {
				d := p.DateTable(context.Background(), x, false)
				got := osTime(t, p, LuaTimeInput{
					Year: d.Year, Month: d.Month, Day: d.Day, Hour: d.Hour, Min: d.Min, Sec: d.Sec,
					HasIsDST: true, IsDST: d.IsDST,
				})
				if got != x {
					t.Fatalf("%s came back as %s", localString(x), localString(got))
				}
			}
		})
	}
}

// When the time exists but not with the requested isdst, the offset comes from
// the nearest time that has it, not from the first one in the year.
func TestTimeTakesNearestOffsetWithIsDST(t *testing.T) {
	// Moscow moved to permanent summer time in 2011, a new standard offset.
	inZone(t, "Europe/Moscow", func(t *testing.T, p *DefaultOsProvider) {
		got := osTime(t, p, LuaTimeInput{Year: 2010, Month: 10, Day: 30, Hour: 12, HasIsDST: true})
		if want := "2010-10-30 13:00:00 +0400"; localString(got) != want {
			t.Errorf("isdst=false in summer = %s, want %s", localString(got), want)
		}
		got = osTime(t, p, LuaTimeInput{Year: 2012, Month: 1, Day: 1, Hour: 12, HasIsDST: true, IsDST: true})
		if want := "2012-01-01 12:00:00 +0400"; localString(got) != want {
			t.Errorf("isdst=true after DST was abolished = %s, want %s", localString(got), want)
		}
	})
}

// Seconds outside a minute are elapsed time, as with C's mktime.
func TestTimeSecondsOverflowIsElapsedTime(t *testing.T) {
	inZone(t, "America/New_York", func(t *testing.T, p *DefaultOsProvider) {
		base := LuaTimeInput{Year: 2024, Month: 3, Day: 9, Hour: 12}
		start := osTime(t, p, base)
		for _, sec := range []int{-86400, -1, 59, 60, 86400, 300 * 86400} {
			in := base
			in.Sec = sec
			if got := osTime(t, p, in); got != start+int64(sec) {
				t.Errorf("sec=%d is %d seconds away", sec, got-start)
			}
		}
	})
}
