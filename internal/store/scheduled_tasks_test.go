package store

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestScheduledRunsPreserveDefinitionRevision(t *testing.T) {
	now := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"scheduled", "manual", "missed", "busy"} {
		t.Run(mode, func(t *testing.T) {
			task, err := PrepareScheduledTask(ScheduledTaskCreate{SessionID: "s", RequestID: "create", Name: "Check", Prompt: "Check project", Schedule: TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}}, now)
			if err != nil {
				t.Fatal(err)
			}
			original := *task
			accept := ScheduledTaskAccept{Revision: task.Revision, ExpectedNextAt: task.NextAt, Now: *task.NextAt}
			if mode == "manual" {
				accept.RequestID = "manual"
			}
			if mode == "missed" || mode == "busy" {
				accept.SkipReason = mode
			}
			run, err := PrepareScheduledTaskRun(task, accept)
			if err != nil {
				t.Fatal(err)
			}
			if task.Revision != original.Revision || !task.UpdatedAt.Equal(original.UpdatedAt) || run.DefinitionRevision != original.Revision {
				t.Fatalf("run changed definition: task=%+v run=%+v", task, run)
			}
			if mode != "manual" {
				if !task.NextAt.After(*original.NextAt) {
					t.Fatal("automatic run did not advance due time")
				}
				// Even once the next occurrence becomes due, an old admission snapshot
				// must not consume that different occurrence.
				accept.Now = *task.NextAt
				before := *task
				if _, err := PrepareScheduledTaskRun(task, accept); !errors.Is(err, ErrScheduleConflict) || !reflect.DeepEqual(before, *task) {
					t.Fatalf("stale occurrence accepted or mutated task: %v", err)
				}
			} else if !task.NextAt.Equal(*original.NextAt) {
				t.Fatal("manual run moved recurring due time")
			}
			name := "Edited"
			if err := ApplyScheduledTaskUpdate(task, ScheduledTaskUpdate{Revision: original.Revision, Name: &name}, accept.Now); err != nil {
				t.Fatalf("execution caused an edit conflict: %v", err)
			}
			var conflict *ScheduleConflictError
			err = ApplyScheduledTaskUpdate(task, ScheduledTaskUpdate{Revision: original.Revision, Delete: true}, accept.Now)
			if !errors.Is(err, ErrScheduleConflict) || !errors.As(err, &conflict) || conflict.Current.Name != name || conflict.Current.Revision != original.Revision+1 || task.Deleted {
				t.Fatalf("stale edit lost conflict snapshot: %+v %v", conflict, err)
			}
		})
	}
}

func TestTaskScheduleCalendar(t *testing.T) {
	for _, tc := range []struct {
		name, zone, clock, after, want string
		days                           []int
	}{
		{"daily", "Asia/Shanghai", "09:00", "2026-09-20T01:00:00Z", "2026-09-21T01:00:00Z", nil},
		{"weekly", "Asia/Singapore", "09:00", "2026-09-21T01:00:00Z", "2026-09-28T01:00:00Z", []int{1}},
		{"spring gap", "America/New_York", "02:30", "2026-03-08T05:00:00Z", "2026-03-09T06:30:00Z", nil},
		{"autumn first", "America/New_York", "01:30", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z", nil},
		{"autumn no repeat", "America/New_York", "01:30", "2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z", nil},
		{"half hour gap", "Australia/Lord_Howe", "02:15", "2026-10-03T13:00:00Z", "2026-10-04T15:15:00Z", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := "daily"
			if len(tc.days) > 0 {
				kind = "weekly"
			}
			schedule := TaskSchedule{Kind: kind, Timezone: tc.zone, Time: tc.clock, Weekdays: tc.days}
			after, _ := time.Parse(time.RFC3339, tc.after)
			got := schedule.Next(after)
			if got == nil || got.Format(time.RFC3339) != tc.want {
				t.Fatalf("next=%v want=%s", got, tc.want)
			}
		})
	}
}

func TestTaskScheduleCron(t *testing.T) {
	for _, tc := range []struct{ expr, zone, after, want string }{
		{"0 * * * *", "Asia/Kathmandu", "2026-09-20T01:15:00Z", "2026-09-20T02:15:00Z"},
		{"0 9,18 * * 1-5", "Asia/Shanghai", "2026-09-18T10:00:00Z", "2026-09-21T01:00:00Z"},
		{"*/15 9-17 * SEP MON-FRI", "Asia/Shanghai", "2026-09-21T01:12:03Z", "2026-09-21T01:15:00Z"},
		{"0 0 29 2 *", "UTC", "2026-01-01T00:00:00Z", "2028-02-29T00:00:00Z"},
		{"30 2 * * *", "America/New_York", "2026-03-08T05:00:00Z", "2026-03-09T06:30:00Z"},
		{"30 1 * * *", "America/New_York", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z"},
		{"30 1 * * *", "America/New_York", "2026-11-01T06:10:00Z", "2026-11-02T06:30:00Z"},
	} {
		schedule := TaskSchedule{Kind: "cron", Cron: tc.expr, Timezone: tc.zone}
		after, err := time.Parse(time.RFC3339, tc.after)
		if err != nil {
			t.Fatal(err)
		}
		if got := schedule.Next(after); got == nil || got.Format(time.RFC3339) != tc.want {
			t.Fatalf("%q after %s: got %v want %s", tc.expr, tc.after, got, tc.want)
		}
	}
}

func TestTaskScheduleTimeBounds(t *testing.T) {
	// Monday 09:00 in the task timezone.
	start := time.Date(2026, 9, 21, 1, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	for _, s := range []TaskSchedule{
		{Kind: "cron", Cron: "0 9 * * MON"},
		{Kind: "daily", Time: "09:00"},
		{Kind: "weekly", Time: "09:00", Weekdays: []int{1}},
	} {
		s.Timezone = "Asia/Shanghai"
		s.StartsAt = &start
		if at := s.Next(start.Add(-30 * 24 * time.Hour)); at == nil || !at.Equal(start) {
			t.Errorf("%s start not inclusive: %v", s.Kind, at)
		}
		s.EndsAt = &end
		if at := s.Next(end.Add(-time.Minute)); at == nil || !at.Equal(end) || s.Next(*at) != nil {
			t.Errorf("%s last occurrence: %v", s.Kind, at)
		}
		s.StartsAt = nil
		if at := s.Next(start.Add(-time.Second)); at == nil || !at.Equal(start) || s.Next(end) != nil {
			t.Errorf("%s standalone end: %v", s.Kind, at)
		}
	}
	in := ScheduledTaskCreate{SessionID: "s", RequestID: "r", Name: "Check", Prompt: "Check"}
	for _, s := range []TaskSchedule{
		{Kind: "once", At: &end, StartsAt: &start},
		{Kind: "daily", Time: "10:00", StartsAt: &end, EndsAt: &start},
		{Kind: "weekly", Weekdays: []int{1}, Time: "10:00", EndsAt: &start},
		{Kind: "cron", Cron: "5 * * * *", StartsAt: &start, EndsAt: &start},
	} {
		in.Schedule = s
		in.Schedule.Timezone = "Asia/Shanghai"
		if _, err := PrepareScheduledTask(in, start.Add(-time.Minute)); !errors.Is(err, ErrInvalidSchedule) {
			t.Errorf("accepted invalid bounds: %+v %v", s, err)
		}
	}
}

func TestTaskScheduleCronRejectsInvalidRules(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := ScheduledTaskCreate{SessionID: "s", RequestID: "r", Name: "Check", Prompt: "Check", Schedule: TaskSchedule{Kind: "cron", Timezone: "UTC"}}
	for _, expr := range []string{"", "@hourly", "@every 1m", "0 * * *", "0 0 * * * *", "60 * * * *", "0 24 * * *", "*/0 * * * *", "0 9 * * 7", "0 0 31 2 *", "0 , * * *", "0, * * * *", "TZ=UTC 0 * * * *"} {
		in.Schedule.Cron = expr
		if _, err := PrepareScheduledTask(in, now); !errors.Is(err, ErrInvalidSchedule) {
			t.Fatalf("invalid cron %q returned %v", expr, err)
		}
	}
	in.Schedule.Cron, in.DelaySeconds = "0 * * * *", 60
	if _, err := PrepareScheduledTask(in, now); !errors.Is(err, ErrInvalidSchedule) {
		t.Fatalf("accepted cron with relative delay: %v", err)
	}
}

func TestTaskScheduleRejectInvalid(t *testing.T) {
	for _, s := range []TaskSchedule{
		{Kind: "daily", Timezone: "UTC", Time: "09:00", Cron: "0 * * * *"},
		{Kind: "cron", Timezone: "UTC", Time: "09:00", Cron: "0 * * * *"},
		{Kind: "cron", Timezone: "UTC", Weekdays: []int{1}, Cron: "0 * * * *"},
		{Kind: "daily", Timezone: "Local", Time: "09:00"},
		{Kind: "daily", Timezone: "UTC", Time: "9:00"},
		{Kind: "weekly", Timezone: "UTC", Time: "09:00"},
		{Kind: "weekly", Timezone: "UTC", Time: "09:00", Weekdays: []int{1, 1}},
		{Kind: "once", Timezone: "UTC"},
	} {
		if s.Validate() == nil {
			t.Fatalf("accepted invalid schedule: %+v", s)
		}
	}
}
