package computer

import (
	"context"
	"errors"
)

const (
	ActionPress      = "press"
	ActionSetValue   = "set_value"
	ActionSelect     = "select"
	ActionSubmit     = "submit"
	ActionClick      = "click"
	ActionDrag       = "drag"
	ActionScroll     = "scroll"
	ActionFocus      = "focus"
	ActionSelectText = "select_text"
	ActionInsertText = "insert_text"
	ActionPressKey   = "press_key"
	ActionTypeText   = "type_text"
	ActionPaste      = "paste"

	PointerButtonLeft  = "left"
	PointerButtonRight = "right"

	MaxAppIDBytes            = 512
	MaxActionValueCharacters = 20_000
	MaxActionsPerCall        = 32

	WindowStatusReady  = "ready"
	WindowStatusNone   = "none"
	WindowStatusFailed = "failed"
)

type Permissions struct {
	Accessibility   bool `json:"accessibility"`
	ScreenRecording bool `json:"screenRecording"`
}

type Frame struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type Window struct {
	Index    int     `json:"index"`
	WindowID *uint32 `json:"windowID,omitempty"`
	Title    *string `json:"title,omitempty"`
	Frame    *Frame  `json:"frame,omitempty"`
}

type AppSelection struct {
	AppPath string `json:"appPath,omitempty"`
	PID     int32  `json:"pid,omitempty"`
}

type ApplicationInstance struct {
	PID     int32  `json:"pid"`
	AppPath string `json:"appPath,omitempty"`
	Active  bool   `json:"active"`
}

type Application struct {
	Instances    []ApplicationInstance `json:"instances"`
	AppID        string                `json:"appID"`
	Name         string                `json:"name"`
	Running      bool                  `json:"running"`
	Active       bool                  `json:"active"`
	Controllable bool                  `json:"controllable"`
}

type CapturableWindow struct {
	WindowID        uint32  `json:"windowID"`
	PID             int32   `json:"pid"`
	AppID           *string `json:"appID,omitempty"`
	ApplicationName *string `json:"applicationName,omitempty"`
	Title           *string `json:"title,omitempty"`
	Frame           Frame   `json:"frame"`
}

type AppList struct {
	Apps []Application `json:"apps"`
}

type NativeUse struct {
	AppID           string             `json:"appID"`
	Name            string             `json:"name"`
	PID             int32              `json:"pid"`
	NewlyLaunched   bool               `json:"newlyLaunched"`
	ForegroundError *Failure           `json:"foregroundError,omitempty"`
	WindowStatus    string             `json:"windowStatus"`
	WindowError     *Failure           `json:"windowError,omitempty"`
	Windows         []CapturableWindow `json:"windows"`
}

type UseResult struct {
	LaunchID     *string            `json:"launchID,omitempty"`
	AppID        string             `json:"appID"`
	Name         string             `json:"name"`
	PID          int32              `json:"pid"`
	WindowStatus string             `json:"windowStatus"`
	WindowError  *Failure           `json:"windowError,omitempty"`
	Windows      []CapturableWindow `json:"windows"`
}

type NativeQuit struct {
	AppID  string `json:"appID"`
	PID    int32  `json:"pid"`
	Closed bool   `json:"closed"`
}

type QuitResult struct {
	LaunchID string `json:"launchID"`
	AppID    string `json:"appID"`
	Name     string `json:"name"`
	PID      int32  `json:"pid"`
	Closed   bool   `json:"closed"`
}

type Element struct {
	ElementID      string   `json:"elementID"`
	Index          *int     `json:"index,omitempty"`
	ParentIndex    *int     `json:"parentIndex,omitempty"`
	WindowIndex    int      `json:"windowIndex"`
	WindowID       *uint32  `json:"windowID,omitempty"`
	Role           *string  `json:"role,omitempty"`
	Subrole        *string  `json:"subrole,omitempty"`
	Label          *string  `json:"label,omitempty"`
	Description    *string  `json:"description,omitempty"`
	Value          *string  `json:"value,omitempty"`
	ValueTruncated bool     `json:"valueTruncated"`
	Secure         bool     `json:"secure"`
	Enabled        *bool    `json:"enabled,omitempty"`
	Focused        *bool    `json:"focused,omitempty"`
	Selected       *bool    `json:"selected,omitempty"`
	Frame          *Frame   `json:"frame,omitempty"`
	Actions        []string `json:"actions"`
}

type Observation struct {
	AppID      string    `json:"appID"`
	WindowID   *uint32   `json:"windowID,omitempty"`
	Name       string    `json:"name"`
	PID        int32     `json:"pid"`
	ObservedAt string    `json:"observedAt"`
	Truncated  bool      `json:"truncated"`
	Windows    []Window  `json:"windows"`
	Elements   []Element `json:"elements"`
}

type Capture struct {
	WindowID    uint32  `json:"windowID"`
	Output      string  `json:"output"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	ScaleFactor float64 `json:"scaleFactor"`
}

type NativeObservationCapture struct {
	Observation      *Observation `json:"observation,omitempty"`
	ObservationError *Failure     `json:"observationError,omitempty"`
	CaptureError     *Failure     `json:"captureError,omitempty"`
	Capture          *Capture     `json:"capture,omitempty"`
}

type FocusState struct {
	AppActive   bool   `json:"appActive"`
	WindowID    uint32 `json:"windowID,omitempty"`
	WindowTitle string `json:"windowTitle,omitempty"`
	ElementID   string `json:"elementID,omitempty"`
	Role        string `json:"role,omitempty"`
	Label       string `json:"label,omitempty"`
}

// Counts describe posting to a process, not application acknowledgement.
// An interrupted worker may leave the count unknown even after posting input.
type PointerProgress struct {
	EventsPosted         *int   `json:"eventsPosted,omitempty"`
	EventsPlanned        *int   `json:"eventsPlanned,omitempty"`
	CleanupReleasePosted bool   `json:"cleanupReleasePosted,omitempty"`
	AppActiveBefore      *bool  `json:"appActiveBefore,omitempty"`
	AppActiveAfter       *bool  `json:"appActiveAfter,omitempty"`
	WindowState          string `json:"windowState,omitempty"`
}

type NativeAction struct {
	PointerProgress *PointerProgress `json:"pointerProgress,omitempty"`
	EffectVerified  bool             `json:"effectVerified"`
	FocusAfter      *FocusState      `json:"focusAfter,omitempty"`
	Delivery        string           `json:"delivery,omitempty"`
	Key             string           `json:"key,omitempty"`
	Modifiers       []string         `json:"modifiers,omitempty"`
	AppID           string           `json:"appID"`
	ElementID       string           `json:"elementID"`
	Action          string           `json:"type"`
	Completed       bool             `json:"completed"`
	X               *float64         `json:"x,omitempty"`
	Y               *float64         `json:"y,omitempty"`
	ToX             *float64         `json:"toX,omitempty"`
	ToY             *float64         `json:"toY,omitempty"`
	Button          string           `json:"button,omitempty"`
	ClickCount      int              `json:"clickCount,omitempty"`
	DeltaX          *int             `json:"deltaX,omitempty"`
	DeltaY          *int             `json:"deltaY,omitempty"`
}

type PointerInput struct {
	Delivery   string
	Action     string
	X          float64
	Y          float64
	ToX        *float64
	ToY        *float64
	Button     string
	ClickCount int
	DeltaX     *int
	DeltaY     *int
}

type Failure struct {
	PointerProgress *PointerProgress `json:"pointerProgress,omitempty"`
	Code            string           `json:"code"`
	Message         string           `json:"message"`
	Permission      string           `json:"permission,omitempty"`
	Permissions     []string         `json:"permissions,omitempty"`
	Retryable       bool             `json:"retryable"`
	Outcome         string           `json:"outcome"`
}

type ActionInput struct {
	Delivery   string   `json:"delivery,omitempty"`
	Key        string   `json:"key,omitempty"`
	Modifiers  []string `json:"modifiers,omitempty"`
	Type       string   `json:"type"`
	ElementID  string   `json:"elementID,omitempty"`
	Value      *string  `json:"value,omitempty"`
	X          *float64 `json:"x,omitempty"`
	Y          *float64 `json:"y,omitempty"`
	ToX        *float64 `json:"toX,omitempty"`
	ToY        *float64 `json:"toY,omitempty"`
	Button     string   `json:"button,omitempty"`
	ClickCount *int     `json:"clickCount,omitempty"`
	DeltaX     *int     `json:"deltaX,omitempty"`
	DeltaY     *int     `json:"deltaY,omitempty"`
}

type ActionsResult struct {
	Actions        []NativeAction `json:"actions"`
	CompletedCount int            `json:"completedCount"`
	FailedIndex    *int           `json:"failedIndex,omitempty"`
	Failure        *Failure       `json:"failure,omitempty"`
}

type Service interface {
	Permissions(ctx context.Context) (Permissions, error)
	ListApps(ctx context.Context, sessionID string) (AppList, error)
	UseApp(ctx context.Context, sessionID, appID string, foreground bool, selection AppSelection) (NativeUse, error)
	QuitApp(ctx context.Context, sessionID, appID string, pid int32) (NativeQuit, error)
	Observe(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int) (Observation, error)
	ObserveCapture(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int, output string, includeAccessibility bool) (NativeObservationCapture, error)
	Act(ctx context.Context, sessionID, appID string, windowID uint32, elementID, action string, value *string) (NativeAction, error)
	Keyboard(ctx context.Context, sessionID, appID string, windowID uint32, input ActionInput) (NativeAction, error)
	Pointer(ctx context.Context, sessionID, appID string, windowID uint32, pointer PointerInput) (NativeAction, error)
}

type Controller interface {
	ListApps(ctx context.Context, sessionID string) (AppList, error)
	UseApp(ctx context.Context, sessionID, appID string, foreground bool, selection AppSelection) (UseResult, error)
	OwnedLaunchAppID(sessionID, launchID string) (string, bool)
	QuitApp(ctx context.Context, sessionID, launchID string) (QuitResult, error)
	Observe(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int) (Observation, error)
	ObserveCapture(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int, output string, includeAccessibility bool) (NativeObservationCapture, error)
	Act(ctx context.Context, sessionID, appID string, windowID uint32, actions []ActionInput) (ActionsResult, error)
	ReleaseSession(ctx context.Context, sessionID string) error
}

type OperationError struct {
	PointerProgress *PointerProgress
	Code            string
	Message         string
	Permission      string
	Permissions     []string
	Retryable       bool
	Outcome         string
	Cause           error
}

func (e *OperationError) Error() string { return e.Message }
func (e *OperationError) Unwrap() error { return e.Cause }

func ErrorFailure(err error) Failure {
	var operationErr *OperationError
	if errors.As(err, &operationErr) {
		return Failure{Code: operationErr.Code, Message: operationErr.Message, Permission: operationErr.Permission, Permissions: operationErr.Permissions, Retryable: operationErr.Retryable, Outcome: validOutcome(operationErr.Outcome), PointerProgress: operationErr.PointerProgress}
	}
	return Failure{Code: "computer_unavailable", Message: err.Error(), Outcome: "unknown"}
}

func invalid(message string) error {
	return &OperationError{Code: "computer_invalid_request", Message: message, Outcome: "not_started"}
}

func validOutcome(outcome string) string {
	switch outcome {
	case "not_started", "completed", "unknown":
		return outcome
	default:
		return "unknown"
	}
}
