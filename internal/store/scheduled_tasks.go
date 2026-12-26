package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // Keep IANA rules available in packaged desktops without a Go installation.
	"unicode/utf8"

	"github.com/robfig/cron/v3"
)

var (
	ErrInvalidSchedule   = errors.New("invalid_schedule")
	ErrScheduleConflict  = errors.New("schedule_conflict")
	ErrScheduledTaskBusy = errors.New("scheduled_task_busy")
)

type TaskSchedule struct {
	Kind     string     `json:"kind"`
	Timezone string     `json:"timezone"`
	At       *time.Time `json:"at,omitempty"`
	Time     string     `json:"time,omitempty"`
	Weekdays []int      `json:"weekdays,omitempty"` // Sunday = 0
	Cron     string     `json:"cron,omitempty"`
	StartsAt *time.Time `json:"startsAt,omitempty"`
	EndsAt   *time.Time `json:"endsAt,omitempty"`
}

// Only minute-resolution calendar expressions are accepted. Keep timezone
// selection in TaskSchedule and exclude descriptors such as @every.
var taskCronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
var cronTerm = regexp.MustCompile(`^(\*|[A-Za-z0-9]+(-[A-Za-z0-9]+)?)(/[0-9]+)?$`)

func (s TaskSchedule) Validate() error {
	_, err := s.compile()
	return err
}

// Compile once when walking a missed range, even for a task due every minute.
func (s TaskSchedule) compile() (func(time.Time) *time.Time, error) {
	next, err := s.compileRule()
	if err != nil || (s.StartsAt == nil && s.EndsAt == nil) {
		return next, err
	}
	if s.Kind == "once" || s.StartsAt != nil && s.StartsAt.IsZero() || s.EndsAt != nil && s.EndsAt.IsZero() ||
		s.StartsAt != nil && s.EndsAt != nil && s.StartsAt.After(*s.EndsAt) {
		return nil, ErrInvalidSchedule
	}
	return func(after time.Time) *time.Time {
		// The calendar returns a strictly later instant. Both bounds are
		// inclusive, but neither creates a new occurrence or replays the past.
		if s.StartsAt != nil && after.Before(*s.StartsAt) {
			after = s.StartsAt.Add(-time.Nanosecond)
		}
		at := next(after)
		if at != nil && s.EndsAt != nil && at.After(*s.EndsAt) {
			return nil
		}
		return at
	}, nil
}

func (s TaskSchedule) compileRule() (func(time.Time) *time.Time, error) {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil || s.Timezone == "" || s.Timezone == "Local" || (s.Kind != "cron" && s.Cron != "") {
		return nil, ErrInvalidSchedule
	}
	switch s.Kind {
	case "once":
		if s.At == nil || s.At.IsZero() || s.Time != "" || len(s.Weekdays) != 0 {
			return nil, ErrInvalidSchedule
		}
		return func(after time.Time) *time.Time {
			if !s.At.After(after) {
				return nil
			}
			at := s.At.UTC()
			return &at
		}, nil
	case "cron":
		if s.At != nil || s.Time != "" || len(s.Weekdays) != 0 || len(s.Cron) > 256 {
			return nil, ErrInvalidSchedule
		}
		// The parser accepts timezone overrides and silently drops empty
		// comma-separated entries. Require complete terms before parsing.
		fields := strings.Fields(s.Cron)
		if len(fields) != 5 {
			return nil, ErrInvalidSchedule
		}
		for _, field := range fields {
			for term := range strings.SplitSeq(field, ",") {
				if !cronTerm.MatchString(term) {
					return nil, ErrInvalidSchedule
				}
			}
		}
		rule, err := taskCronParser.Parse(s.Cron)
		if err != nil {
			return nil, ErrInvalidSchedule
		}
		return func(after time.Time) *time.Time {
			// Iterate local clock readings on a UTC calendar, then resolve
			// gaps and repeated times just like daily and weekly tasks.
			_, offset := after.In(loc).Zone()
			wall := after.UTC().Add(time.Duration(offset) * time.Second)
			for wall = rule.Next(wall); !wall.IsZero(); wall = rule.Next(wall) {
				if at := firstTaskTime(wall, loc); at != nil && at.After(after) {
					return at
				}
			}
			return nil
		}, nil
	case "daily", "weekly":
		clock, err := time.Parse("15:04", s.Time)
		if s.At != nil || err != nil || clock.Format("15:04") != s.Time {
			return nil, ErrInvalidSchedule
		}
		if s.Kind == "daily" && len(s.Weekdays) > 0 || s.Kind == "weekly" && len(s.Weekdays) == 0 {
			return nil, ErrInvalidSchedule
		}
		seen := map[int]bool{}
		for _, d := range s.Weekdays {
			if d < 0 || d > 6 || seen[d] {
				return nil, ErrInvalidSchedule
			}
			seen[d] = true
		}
		return func(after time.Time) *time.Time {
			local := after.In(loc)
			day := time.Date(local.Year(), local.Month(), local.Day(), clock.Hour(), clock.Minute(), 0, 0, time.UTC)
			for n := 0; n < 16; n++ {
				wall := day.AddDate(0, 0, n)
				if s.Kind == "weekly" && !seen[int(wall.Weekday())] {
					continue
				}
				if at := firstTaskTime(wall, loc); at != nil && at.After(after) {
					return at
				}
			}
			return nil
		}, nil
	default:
		return nil, ErrInvalidSchedule
	}
}

// Resolve a wall clock reading in chronological zone order. A spring gap
// has no match. Only the earlier instant of a repeated time is eligible.
func firstTaskTime(wall time.Time, loc *time.Location) *time.Time {
	for probe := wall.Add(-36 * time.Hour); !probe.After(wall.Add(36 * time.Hour)); {
		local := probe.In(loc)
		_, offset := local.Zone()
		_, end := local.ZoneBounds()
		at := wall.Add(-time.Duration(offset) * time.Second)
		if !at.Before(probe) && (end.IsZero() || at.Before(end)) {
			return &at
		}
		if end.IsZero() || !end.After(probe) {
			break
		}
		probe = end
	}
	return nil
}

// Next returns the first future occurrence.
func (s TaskSchedule) Next(after time.Time) *time.Time {
	next, err := s.compile()
	if err != nil {
		return nil
	}
	return next(after)
}

type ScheduledTask struct {
	ID               string       `json:"id"`
	SessionID        string       `json:"sessionID"`
	Name             string       `json:"name"`
	Prompt           string       `json:"prompt"`
	Schedule         TaskSchedule `json:"schedule"`
	Enabled          bool         `json:"enabled"`
	Deleted          bool         `json:"deleted,omitempty"`
	Revision         int64        `json:"revision"` // Definition edits only; execution does not change it.
	ScheduleRevision int64        `json:"scheduleRevision"`
	NextAt           *time.Time   `json:"nextAt,omitempty"`
	CreatedAt        time.Time    `json:"createdAt"`
	UpdatedAt        time.Time    `json:"updatedAt"`
	RequestID        string       `json:"-"`
	RequestHash      string       `json:"-"`
}

type ScheduledTaskCreate struct {
	SessionID    string                   `json:"sessionID"`
	NewSession   *ScheduledTaskNewSession `json:"newSession,omitempty"`
	RequestID    string                   `json:"requestID"`
	Name         string                   `json:"name"`
	Prompt       string                   `json:"prompt"`
	Schedule     TaskSchedule             `json:"schedule"`
	DelaySeconds int64                    `json:"delaySeconds,omitempty"`
}

// ScheduledTaskNewSession only chooses the model. Permissions, project access,
// loaded apps and mode use ordinary new-session defaults, never another session.
type ScheduledTaskNewSession struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}
type ScheduledTaskRef struct {
	TaskID   string `json:"taskID"`
	Revision int64  `json:"revision"`
}

type ScheduledTaskUpdate struct {
	Revision int64         `json:"revision"`
	Name     *string       `json:"name,omitempty"`
	Prompt   *string       `json:"prompt,omitempty"`
	Schedule *TaskSchedule `json:"schedule,omitempty"`
	Enabled  *bool         `json:"enabled,omitempty"`
	Delete   bool          `json:"delete,omitempty"`
}

// ScheduleConflictError carries the definition seen inside the update transaction.
// Callers must reconcile their edit with Current rather than blindly retrying it.
type ScheduleConflictError struct {
	ExpectedRevision int64
	Current          ScheduledTask
}

func (e *ScheduleConflictError) Error() string { return ErrScheduleConflict.Error() }
func (e *ScheduleConflictError) Unwrap() error { return ErrScheduleConflict }
func (e *ScheduleConflictError) Details() map[string]any {
	return map[string]any{
		"error": ErrScheduleConflict.Error(), "executed": false,
		"expectedRevision": e.ExpectedRevision, "currentRevision": e.Current.Revision,
		"current": e.Current,
	}
}

func PrepareScheduledTask(in ScheduledTaskCreate, now time.Time) (*ScheduledTask, error) {
	in.Name, in.Prompt = strings.TrimSpace(in.Name), strings.TrimSpace(in.Prompt)
	if (in.SessionID == "") == (in.NewSession == nil) || in.RequestID == "" || len(in.RequestID) > 256 || !validTaskText(in.Name, in.Prompt) {
		return nil, ErrInvalidSchedule
	}
	if in.NewSession != nil && (strings.TrimSpace(in.NewSession.Provider) == "" || strings.TrimSpace(in.NewSession.Model) == "") {
		return nil, ErrInvalidSchedule
	}
	raw, _ := json.Marshal(in)
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	if in.NewSession != nil {
		// Stable across response loss and daemon restart; the persisted task's
		// existing (session_id, request_id) key remains the sole deduplication source.
		in.SessionID = fmt.Sprintf("sess_schedule_%x", sha256.Sum256([]byte(in.RequestID)))
	}
	if in.DelaySeconds != 0 {
		if in.DelaySeconds < 1 || in.DelaySeconds > 366*86400 || in.Schedule.Kind != "once" || in.Schedule.At != nil {
			return nil, ErrInvalidSchedule
		}
		at := now.Add(time.Duration(in.DelaySeconds) * time.Second).UTC().Truncate(time.Millisecond)
		in.Schedule.At = &at
	}
	next, err := in.Schedule.compile()
	if err != nil {
		return nil, err
	}
	due := next(now)
	if due == nil && in.Schedule.Kind != "once" {
		return nil, ErrInvalidSchedule
	}
	return &ScheduledTask{ID: NewID("schedule"), SessionID: in.SessionID, Name: in.Name, Prompt: in.Prompt, Schedule: in.Schedule, Enabled: true, Revision: 1, ScheduleRevision: 1, NextAt: due, CreatedAt: now, UpdatedAt: now, RequestID: in.RequestID, RequestHash: hash}, nil
}
func validTaskText(name, prompt string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 100 && prompt != "" && len(prompt) <= 65536
}
func ApplyScheduledTaskUpdate(t *ScheduledTask, in ScheduledTaskUpdate, now time.Time) error {
	if t.Deleted {
		return ErrNotFound
	}
	if t.Revision != in.Revision {
		return &ScheduleConflictError{ExpectedRevision: in.Revision, Current: *t}
	}
	if in.Name != nil {
		t.Name = strings.TrimSpace(*in.Name)
	}
	if in.Prompt != nil {
		t.Prompt = strings.TrimSpace(*in.Prompt)
	}
	if !validTaskText(t.Name, t.Prompt) {
		return ErrInvalidSchedule
	}
	if in.Schedule != nil {
		next := in.Schedule.Next(now)
		if next == nil {
			return ErrInvalidSchedule
		}
		t.Schedule = *in.Schedule
		t.ScheduleRevision++
		t.NextAt = next
	}
	if in.Enabled != nil {
		if *in.Enabled && !t.Enabled {
			if t.Schedule.Kind == "once" && t.NextAt == nil && in.Schedule == nil {
				return ErrInvalidSchedule
			}
			t.NextAt = t.Schedule.Next(now)
			if t.NextAt == nil {
				return ErrInvalidSchedule
			}
		}
		t.Enabled = *in.Enabled
	}
	if in.Delete {
		t.Deleted = true
		t.Enabled = false
	}
	t.Revision++
	t.UpdatedAt = now
	return nil
}

type ScheduledTaskRun struct {
	Schedule           TaskSchedule `json:"schedule"`
	ID                 string       `json:"id"`
	TaskID             string       `json:"taskID"`
	SessionID          string       `json:"sessionID"`
	Name               string       `json:"name"`
	Prompt             string       `json:"prompt"`
	DefinitionRevision int64        `json:"definitionRevision"`
	Source             string       `json:"source"`
	ScheduledFor       time.Time    `json:"scheduledFor"`
	AcceptedAt         time.Time    `json:"acceptedAt"`
	ClientMessageID    string       `json:"clientMessageID"`
	Handoff            string       `json:"handoff"` // pending, submitted, skipped, failed; never a copy of turn status
	Reason             string       `json:"reason,omitempty"`
	SkippedThrough     *time.Time   `json:"skippedThrough,omitempty"`
	Key                string       `json:"-"`
}

func (r ScheduledTaskRun) SkippedCount() int {
	if r.SkippedThrough == nil {
		return 1
	}
	next, err := r.Schedule.compile()
	if err != nil {
		return 1
	}
	count := 1
	for at := next(r.ScheduledFor); at != nil && !at.After(*r.SkippedThrough); at = next(*at) {
		count++
	}
	return count
}

type ScheduledTaskAccept struct {
	Revision       int64
	ExpectedNextAt *time.Time // Required for automatic acceptance; guards the exact due occurrence.
	RequestID      string     // manual only
	Now            time.Time
	SkipReason     string
}

func PrepareScheduledTaskRun(t *ScheduledTask, in ScheduledTaskAccept) (*ScheduledTaskRun, error) {
	if t.Deleted {
		return nil, ErrNotFound
	}
	if t.Revision != in.Revision {
		return nil, ErrScheduleConflict
	}
	source, key, at := "manual", "manual:"+in.RequestID, in.Now
	if in.RequestID == "" {
		if !t.Enabled || t.NextAt == nil || in.ExpectedNextAt == nil || !t.NextAt.Equal(*in.ExpectedNextAt) || t.NextAt.After(in.Now) {
			return nil, ErrScheduleConflict
		}
		source = "scheduled"
		at = *t.NextAt
		key = fmt.Sprintf("scheduled:%d:%d", t.ScheduleRevision, at.UnixMilli())
	}
	r := &ScheduledTaskRun{ID: NewID("scheduled_run"), TaskID: t.ID, SessionID: t.SessionID, Name: t.Name, Prompt: t.Prompt, Schedule: t.Schedule, DefinitionRevision: t.Revision, Source: source, ScheduledFor: at, AcceptedAt: in.Now, Handoff: "pending", Key: key}
	r.ClientMessageID = r.ID
	if in.SkipReason != "" {
		r.Handoff = "skipped"
		r.Reason = in.SkipReason
		if in.SkipReason == "missed" {
			v := in.Now
			if end := t.Schedule.EndsAt; end != nil && v.After(*end) {
				v = *end
			}
			r.SkippedThrough = &v
		}
	}
	if t.Schedule.Kind == "once" {
		t.NextAt = nil
	} else if source == "scheduled" {
		t.NextAt = t.Schedule.Next(in.Now)
	}
	return r, nil
}

type ScheduledTaskStore interface {
	GetScheduledTaskTurn(context.Context, string, string) (*ConversationTurn, error)
	GetScheduledTaskRun(context.Context, string, string) (*ScheduledTaskRun, error)
	CreateScheduledTask(context.Context, *ScheduledTask, *Session) (*ScheduledTask, error)
	GetScheduledTask(context.Context, string) (*ScheduledTask, error)
	ListScheduledTasks(context.Context, string, bool) ([]*ScheduledTask, error)
	UpdateScheduledTask(context.Context, string, ScheduledTaskUpdate, time.Time) (*ScheduledTask, error)
	DeleteScheduledTasks(context.Context, string, []ScheduledTaskRef, time.Time) ([]*ScheduledTask, error)
	AcceptScheduledTask(context.Context, string, ScheduledTaskAccept) (*ScheduledTaskRun, error)
	ListScheduledTaskRuns(context.Context, string, int, int) ([]*ScheduledTaskRun, error)
	PendingScheduledTaskRuns(context.Context) ([]*ScheduledTaskRun, error)
	SetScheduledTaskHandoff(context.Context, string, string, string) error
	FindQueuedInput(context.Context, string, string) (*QueuedInput, error)
	FindInputTurn(context.Context, string, string) (*Turn, error)
	FindRetryTurn(context.Context, string, string) (*Turn, error)
}
