package computer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type launchRecord struct {
	launchID string
	appID    string
	name     string
	pid      int32
}

// A lease survives only while it owns launches or an app entry is in flight.
// Releasing a session detaches it immediately, so late app entries cannot
// recreate ownership or affect a new lease for the same session ID.
type launchLease struct {
	owned    map[string]launchRecord
	uses     int
	released bool
}

type Manager struct {
	service  Service
	write    chan struct{}
	mu       sync.Mutex
	launches map[string]*launchLease
}

func NewManager(service Service) *Manager {
	return &Manager{
		service:  service,
		write:    make(chan struct{}, 1),
		launches: map[string]*launchLease{},
	}
}

func (m *Manager) ListApps(ctx context.Context, sessionID string) (AppList, error) {
	if err := validateSessionID(sessionID); err != nil {
		return AppList{}, err
	}
	apps, err := m.service.ListApps(ctx, sessionID)
	if err != nil {
		return AppList{}, err
	}
	seen := make(map[string]struct{}, len(apps.Apps))
	for _, app := range apps.Apps {
		if strings.TrimSpace(app.AppID) == "" || len(app.AppID) > MaxAppIDBytes || strings.TrimSpace(app.Name) == "" || app.Active && !app.Running {
			return AppList{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app inventory returned an invalid application", Outcome: "not_started"}
		}
		if _, exists := seen[app.AppID]; exists {
			return AppList{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app inventory returned duplicate application IDs", Outcome: "not_started"}
		}
		seen[app.AppID] = struct{}{}
	}
	return apps, nil
}

func (m *Manager) UseApp(ctx context.Context, sessionID, appID string, foreground bool, selection AppSelection) (UseResult, error) {
	if err := validateApp(sessionID, appID); err != nil {
		return UseResult{}, err
	}
	if err := ValidateAppSelection(selection); err != nil {
		return UseResult{}, err
	}
	lease := m.beginAppUse(sessionID)
	defer m.endAppUse(sessionID, lease)
	if err := m.acquireWrite(ctx, "app use"); err != nil {
		return UseResult{}, err
	}
	defer m.releaseWrite()
	m.mu.Lock()
	released := lease.released
	m.mu.Unlock()
	if released {
		return UseResult{}, &OperationError{Code: "computer_action_cancelled", Message: "Computer Use session was released before app entry", Outcome: "not_started", Cause: context.Canceled}
	}
	candidateLaunchID, err := newLaunchID()
	if err != nil {
		return UseResult{}, err
	}

	native, err := m.service.UseApp(ctx, sessionID, appID, foreground, selection)
	if err != nil {
		return UseResult{}, err
	}
	if native.AppID != appID || native.PID <= 0 || selection.PID != 0 && native.PID != selection.PID || strings.TrimSpace(native.Name) == "" {
		return UseResult{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app entry returned an invalid result", Outcome: "unknown"}
	}
	if !validWindowDiscovery(native.WindowStatus, native.WindowError, len(native.Windows)) {
		return UseResult{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app entry returned an invalid window status", Outcome: "unknown"}
	}
	for _, window := range native.Windows {
		if window.WindowID == 0 || window.PID != native.PID || window.AppID == nil || *window.AppID != native.AppID || window.Frame.Width <= 0 || window.Frame.Height <= 0 {
			return UseResult{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app entry returned an invalid window", Outcome: "unknown"}
		}
	}
	m.mu.Lock()
	if lease.released {
		m.mu.Unlock()
		failure := &OperationError{Code: "computer_action_cancelled", Message: "Computer Use app entry completed after its session was released", Outcome: "unknown", Cause: context.Canceled}
		if native.NewlyLaunched {
			// The app entry already owns the global write slot. Cleanup gets its
			// own bounded budget even if the old turn has already been cancelled.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := m.quitReleasedLaunch(cleanupCtx, sessionID, launchRecord{appID: native.AppID, pid: native.PID}); err != nil {
				slog.Warn("computer: late app launch cleanup failed", "sessionID", sessionID, "err", err)
				failure.Message += ": " + err.Error()
				failure.Cause = errors.Join(context.Canceled, err)
			}
		}
		return UseResult{}, failure
	}
	defer m.mu.Unlock()
	result := UseResult{AppID: native.AppID, Name: native.Name, PID: native.PID, WindowStatus: native.WindowStatus, WindowError: native.WindowError, Windows: native.Windows}
	if native.NewlyLaunched {
		launchID := candidateLaunchID
		lease.owned[launchID] = launchRecord{launchID: launchID, appID: native.AppID, name: native.Name, pid: native.PID}
		result.LaunchID = &launchID
	} else {
		for _, record := range lease.owned {
			if record.appID == native.AppID && record.pid == native.PID {
				existingLaunchID := record.launchID
				result.LaunchID = &existingLaunchID
				result.Name = record.name
				break
			}
		}
	}
	// Foreground activation can fail after launch. Keep the validated process
	// owned even when this optional error is malformed, so release can clean it
	// up and another app entry can recover the original launch ID.
	if failure := native.ForegroundError; failure != nil {
		if !foreground || !strings.HasPrefix(failure.Code, "computer_") || len(failure.Code) <= len("computer_") || strings.TrimSpace(failure.Code) != failure.Code || strings.TrimSpace(failure.Message) == "" || failure.Outcome != "unknown" || failure.Retryable {
			return UseResult{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use app entry returned an invalid foreground error", Outcome: "unknown"}
		}
		return UseResult{}, &OperationError{Code: failure.Code, Message: failure.Message, Permission: failure.Permission, Permissions: failure.Permissions, Outcome: "unknown"}
	}
	return result, nil
}

func (m *Manager) QuitApp(ctx context.Context, sessionID, launchID string) (QuitResult, error) {
	if err := validateSessionID(sessionID); err != nil {
		return QuitResult{}, err
	}
	launchID = strings.TrimSpace(launchID)
	if launchID == "" {
		return QuitResult{}, invalid("launchID is required")
	}
	if err := m.acquireWrite(ctx, "quit"); err != nil {
		return QuitResult{}, err
	}
	defer m.releaseWrite()

	record, lease, ok := m.getLaunch(sessionID, launchID)
	if !ok {
		return QuitResult{}, &OperationError{Code: "computer_launch_not_owned", Message: "application launch is not owned by this session", Outcome: "not_started"}
	}
	native, err := m.service.QuitApp(ctx, sessionID, record.appID, record.pid)
	if err != nil {
		return QuitResult{}, err
	}
	if native.AppID != record.appID || native.PID != record.pid {
		return QuitResult{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use quit returned an invalid result", Outcome: "unknown"}
	}
	if native.Closed {
		m.deleteLaunch(sessionID, lease, launchID)
	}
	return QuitResult{LaunchID: launchID, AppID: record.appID, Name: record.name, PID: record.pid, Closed: native.Closed}, nil
}

func (m *Manager) OwnedLaunchAppID(sessionID, launchID string) (string, bool) {
	record, _, ok := m.getLaunch(strings.TrimSpace(sessionID), strings.TrimSpace(launchID))
	if !ok {
		return "", false
	}
	return record.appID, true
}

func (m *Manager) Observe(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int) (Observation, error) {
	if err := validateTarget(sessionID, appID, windowID); err != nil {
		return Observation{}, err
	}
	if maxElements == 0 {
		maxElements = 200
	}
	if maxElements < 1 || maxElements > 1_000 {
		return Observation{}, invalid("maxElements must be between 1 and 1000")
	}
	snapshot, err := m.service.Observe(ctx, sessionID, appID, windowID, maxElements)
	if err != nil {
		return Observation{}, err
	}
	return validateObservation(appID, windowID, snapshot)
}

func (m *Manager) ObserveCapture(ctx context.Context, sessionID, appID string, windowID uint32, maxElements int, output string, includeAccessibility bool) (NativeObservationCapture, error) {
	if err := validateTarget(sessionID, appID, windowID); err != nil {
		return NativeObservationCapture{}, err
	}
	if maxElements == 0 {
		maxElements = 200
	}
	if maxElements < 1 || maxElements > 1_000 {
		return NativeObservationCapture{}, invalid("maxElements must be between 1 and 1000")
	}
	if strings.TrimSpace(output) == "" {
		return NativeObservationCapture{}, invalid("output is required")
	}
	native, err := m.service.ObserveCapture(ctx, sessionID, appID, windowID, maxElements, output, includeAccessibility)
	if err != nil {
		return NativeObservationCapture{}, err
	}
	if (native.Capture == nil) == (native.CaptureError == nil) ||
		includeAccessibility && ((native.Observation == nil) == (native.ObservationError == nil)) ||
		!includeAccessibility && (native.Observation != nil || native.ObservationError != nil) {
		return NativeObservationCapture{}, &OperationError{Code: "computer_invalid_response", Message: "observation channels must each return a result or an error", Outcome: "not_started"}
	}
	if native.Capture != nil && !validCapture(*native.Capture, windowID, output) {
		return NativeObservationCapture{}, &OperationError{Code: "computer_invalid_response", Message: "Computer Use capture returned an invalid result", Outcome: "not_started"}
	}
	if native.Observation != nil {
		validated, err := validateObservation(appID, windowID, *native.Observation)
		if err != nil {
			return NativeObservationCapture{}, err
		}
		native.Observation = &validated
	}
	return native, nil
}

func validCapture(captured Capture, windowID uint32, output string) bool {
	return captured.WindowID == windowID && filepath.Clean(captured.Output) == filepath.Clean(output) && captured.Width > 0 && captured.Height > 0 && captured.ScaleFactor > 0
}

func (m *Manager) Act(ctx context.Context, sessionID, appID string, windowID uint32, actions []ActionInput) (ActionsResult, error) {
	if err := validateTarget(sessionID, appID, windowID); err != nil {
		return ActionsResult{}, err
	}
	validated, err := NormalizeActions(actions)
	if err != nil {
		return ActionsResult{}, err
	}

	if err := m.acquireWrite(ctx, "actions"); err != nil {
		return ActionsResult{}, err
	}
	defer m.releaseWrite()

	result := ActionsResult{Actions: make([]NativeAction, 0, len(validated))}
	for index, action := range validated {
		var native NativeAction
		var actionErr error
		if err := ctx.Err(); err != nil {
			// A dispatched native action can finish while cancellation drains it.
			// Keep that result, but do not dispatch another item in the batch.
			actionErr = &OperationError{Code: "computer_action_cancelled", Message: "Computer Use actions cancelled", Outcome: "not_started", Cause: err}
		} else if action.ElementID != "" {
			native, actionErr = m.service.Act(ctx, sessionID, appID, windowID, action.ElementID, action.Type, action.Value)
		} else if isKeyboardAction(action.Type) {
			native, actionErr = m.service.Keyboard(ctx, sessionID, appID, windowID, action)
		} else {
			native, actionErr = m.service.Pointer(ctx, sessionID, appID, windowID, pointerInput(action))
		}
		if actionErr != nil {
			failure := ErrorFailure(actionErr)
			result.FailedIndex = &index
			result.Failure = &failure
			return result, nil
		}
		if !matchesActionResult(native, appID, action) {
			failure := ErrorFailure(&OperationError{Code: "computer_invalid_response", Message: "Computer Use actions returned an invalid result", Outcome: "unknown"})
			result.FailedIndex = &index
			result.Failure = &failure
			return result, nil
		}
		result.Actions = append(result.Actions, native)
		result.CompletedCount++
	}
	return result, nil
}

func NormalizeActions(actions []ActionInput) ([]ActionInput, error) {
	if len(actions) < 1 || len(actions) > MaxActionsPerCall {
		return nil, invalid("actions must contain between 1 and 32 items")
	}
	validated := make([]ActionInput, len(actions))
	for index, action := range actions {
		resolved, err := normalizeAction(action)
		if err != nil {
			return nil, invalid(fmt.Sprintf("actions[%d]: %s", index, err.Error()))
		}
		validated[index] = resolved
	}
	return validated, nil
}

func normalizeAction(action ActionInput) (ActionInput, error) {
	action.Type = strings.TrimSpace(action.Type)
	action.ElementID = strings.TrimSpace(action.ElementID)
	action.Button = strings.TrimSpace(action.Button)
	if isKeyboardAction(action.Type) {
		return normalizeKeyboard(action)
	}
	if action.Key != "" || len(action.Modifiers) > 0 {
		return action, invalid("key and modifiers are only for press_key")
	}
	if isSemanticAction(action.Type) {
		if action.ElementID == "" {
			return action, invalid("elementID is required for semantic actions")
		}
		if hasPointerFields(action) {
			return action, invalid("pointer fields are allowed only for click, drag, and scroll")
		}
		requiresValue := action.Type == ActionSetValue || action.Type == ActionSelectText || action.Type == ActionInsertText
		if requiresValue && action.Value == nil {
			return action, invalid("value is required for set_value/select_text/insert_text")
		}
		if !requiresValue && action.Value != nil {
			return action, invalid("value is allowed only for set_value/select_text/insert_text")
		}
		if action.Value != nil && utf8.RuneCountInString(*action.Value) > MaxActionValueCharacters {
			return action, invalid("value is too long")
		}
		return action, nil
	}
	if action.Type != ActionClick && action.Type != ActionDrag && action.Type != ActionScroll {
		return action, invalid("type must be press, set_value, select, submit, focus, select_text, insert_text, press_key, type_text, paste, click, drag, or scroll")
	}
	if action.Delivery != "" && action.Delivery != "foreground" && action.Delivery != "background" {
		return action, invalid("delivery must be foreground or background")
	}
	if action.Delivery == "" {
		action.Delivery = "background"
	}
	if action.ElementID != "" || action.Value != nil {
		return action, invalid("elementID and value must be omitted for pointer actions")
	}
	if action.X == nil || action.Y == nil || !normalizedCoordinate(*action.X) || !normalizedCoordinate(*action.Y) {
		return action, invalid("x and y must be normalized window coordinates between 0 inclusive and 1 exclusive")
	}
	switch action.Type {
	case ActionClick:
		if action.ToX != nil || action.ToY != nil || action.DeltaX != nil || action.DeltaY != nil {
			return action, invalid("click accepts only x, y, button, and clickCount")
		}
		if action.Button == "" {
			action.Button = PointerButtonLeft
		}
		if action.Button != PointerButtonLeft && action.Button != PointerButtonRight {
			return action, invalid("click button must be left or right")
		}
		if action.ClickCount == nil {
			count := 1
			action.ClickCount = &count
		}
		if *action.ClickCount != 1 && !(action.Button == PointerButtonLeft && *action.ClickCount == 2) {
			return action, invalid("clickCount must be 1, or 2 for the left button")
		}
	case ActionDrag:
		if action.ToX == nil || action.ToY == nil || !normalizedCoordinate(*action.ToX) || !normalizedCoordinate(*action.ToY) {
			return action, invalid("drag requires normalized toX and toY between 0 inclusive and 1 exclusive")
		}
		if action.Button != "" || action.ClickCount != nil || action.DeltaX != nil || action.DeltaY != nil {
			return action, invalid("drag accepts only start and end coordinates")
		}
	case ActionScroll:
		if action.ToX != nil || action.ToY != nil || action.Button != "" || action.ClickCount != nil {
			return action, invalid("scroll accepts only x, y, deltaX, and deltaY")
		}
		if action.DeltaX == nil {
			zero := 0
			action.DeltaX = &zero
		}
		if action.DeltaY == nil {
			zero := 0
			action.DeltaY = &zero
		}
		if (*action.DeltaX == 0 && *action.DeltaY == 0) || *action.DeltaX < -5_000 || *action.DeltaX > 5_000 || *action.DeltaY < -5_000 || *action.DeltaY > 5_000 {
			return action, invalid("scroll deltas must be non-zero in total and between -5000 and 5000")
		}
	}
	return action, nil
}

func isSemanticAction(actionType string) bool {
	return actionType == ActionPress || actionType == ActionSetValue || actionType == ActionSelect || actionType == ActionSubmit || actionType == ActionFocus || actionType == ActionSelectText || actionType == ActionInsertText
}

func hasPointerFields(action ActionInput) bool {
	return action.Delivery != "" || action.X != nil || action.Y != nil || action.ToX != nil || action.ToY != nil || action.Button != "" || action.ClickCount != nil || action.DeltaX != nil || action.DeltaY != nil
}

func pointerInput(action ActionInput) PointerInput {
	pointer := PointerInput{
		Delivery: action.Delivery,
		Action:   action.Type, X: *action.X, Y: *action.Y, ToX: action.ToX, ToY: action.ToY,
		Button: action.Button, DeltaX: action.DeltaX, DeltaY: action.DeltaY,
	}
	if action.ClickCount != nil {
		pointer.ClickCount = *action.ClickCount
	}
	return pointer
}

func matchesActionResult(native NativeAction, appID string, action ActionInput) bool {
	if action.ElementID != "" {
		return native.Completed && native.AppID == appID && native.ElementID == action.ElementID && native.Action == action.Type
	}
	if isKeyboardAction(action.Type) {
		return native.Completed && native.AppID == appID && native.ElementID == "" && native.Action == action.Type && native.Key == action.Key && slices.Equal(native.Modifiers, action.Modifiers)
	}
	return matchesPointerResult(native, appID, pointerInput(action))
}

func normalizedCoordinate(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value < 1
}

func matchesPointerResult(native NativeAction, appID string, pointer PointerInput) bool {
	if native.Delivery != pointer.Delivery {
		return false
	}
	if !native.Completed || native.AppID != appID || native.ElementID != "" || native.Action != pointer.Action ||
		native.X == nil || native.Y == nil || *native.X != pointer.X || *native.Y != pointer.Y {
		return false
	}
	switch pointer.Action {
	case ActionClick:
		return native.ToX == nil && native.ToY == nil && native.Button == pointer.Button &&
			native.ClickCount == pointer.ClickCount && native.DeltaX == nil && native.DeltaY == nil
	case ActionDrag:
		return native.ToX != nil && native.ToY != nil && *native.ToX == *pointer.ToX && *native.ToY == *pointer.ToY &&
			native.Button == "" && native.ClickCount == 0 && native.DeltaX == nil && native.DeltaY == nil
	case ActionScroll:
		return native.ToX == nil && native.ToY == nil && native.Button == "" && native.ClickCount == 0 &&
			native.DeltaX != nil && native.DeltaY != nil && *native.DeltaX == *pointer.DeltaX && *native.DeltaY == *pointer.DeltaY
	default:
		return false
	}
}

func (m *Manager) ReleaseSession(ctx context.Context, sessionID string) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	m.mu.Lock()
	lease := m.launches[sessionID]
	if lease == nil {
		m.mu.Unlock()
		return nil
	}
	delete(m.launches, sessionID)
	lease.released = true
	hasLaunches := len(lease.owned) > 0
	m.mu.Unlock()
	if !hasLaunches {
		return nil
	}
	if err := m.acquireWrite(ctx, "release"); err != nil {
		// Ownership is already revoked, but keep the detached lease until its
		// cleanup gets the write slot. Cancellation is not permission to forget it.
		go func() {
			_ = m.acquireWrite(context.Background(), "release")
			defer m.releaseWrite()
			if err := m.cleanupReleasedLaunches(sessionID, lease); err != nil {
				slog.Warn("computer: queued session cleanup incomplete", "sessionID", sessionID, "err", err)
			}
		}()
		return fmt.Errorf("session cleanup queued after write wait: %w", err)
	}
	defer m.releaseWrite()
	return m.cleanupReleasedLaunches(sessionID, lease)
}

func (m *Manager) cleanupReleasedLaunches(sessionID string, lease *launchLease) error {
	var errs []error
	for _, record := range m.takeReleasedLaunches(lease) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := m.quitReleasedLaunch(ctx, sessionID, record); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	return errors.Join(errs...)
}

func (m *Manager) takeReleasedLaunches(lease *launchLease) map[string]launchRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	owned := lease.owned
	lease.owned = nil
	return owned
}

func (m *Manager) quitReleasedLaunch(ctx context.Context, sessionID string, record launchRecord) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("release app %s (PID %d): %w", record.appID, record.pid, err)
	}
	native, err := m.service.QuitApp(ctx, sessionID, record.appID, record.pid)
	if err == nil {
		switch {
		case native.AppID != record.appID || native.PID != record.pid:
			err = &OperationError{Code: "computer_invalid_response", Message: "Computer Use quit returned an invalid result", Outcome: "unknown"}
		case !native.Closed:
			err = errors.New("application did not close and may require user attention")
		}
	}
	if err != nil {
		return fmt.Errorf("release app %s (PID %d): %w", record.appID, record.pid, err)
	}
	return nil
}

func validWindowDiscovery(status string, failure *Failure, windowCount int) bool {
	switch status {
	case WindowStatusReady:
		return windowCount > 0 && failure == nil
	case WindowStatusNone:
		return windowCount == 0 && failure == nil
	case WindowStatusFailed:
		return windowCount == 0 && failure != nil && strings.TrimSpace(failure.Code) != "" && strings.TrimSpace(failure.Message) != ""
	default:
		return false
	}
}

func (m *Manager) acquireWrite(ctx context.Context, operation string) error {
	select {
	case m.write <- struct{}{}:
		return nil
	case <-ctx.Done():
		return &OperationError{Code: "computer_action_cancelled", Message: "Computer Use " + operation + " was cancelled", Outcome: "not_started", Cause: ctx.Err()}
	}
}

func (m *Manager) releaseWrite() {
	<-m.write
}

func (m *Manager) beginAppUse(sessionID string) *launchLease {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.launches[sessionID]
	if lease == nil {
		lease = &launchLease{owned: map[string]launchRecord{}}
		m.launches[sessionID] = lease
	}
	lease.uses++
	return lease
}

func (m *Manager) endAppUse(sessionID string, lease *launchLease) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease.uses--
	if lease.uses == 0 && len(lease.owned) == 0 && m.launches[sessionID] == lease {
		delete(m.launches, sessionID)
	}
}

func (m *Manager) getLaunch(sessionID, launchID string) (launchRecord, *launchLease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	lease := m.launches[sessionID]
	if lease == nil {
		return launchRecord{}, nil, false
	}
	record, ok := lease.owned[launchID]
	return record, lease, ok
}

func (m *Manager) deleteLaunch(sessionID string, lease *launchLease, launchID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(lease.owned, launchID)
	if len(lease.owned) == 0 && lease.uses == 0 && m.launches[sessionID] == lease {
		delete(m.launches, sessionID)
	}
}

func validateObservation(appID string, windowID uint32, snapshot Observation) (Observation, error) {
	if snapshot.AppID != appID || snapshot.WindowID == nil || *snapshot.WindowID != windowID {
		return Observation{}, &OperationError{Code: "computer_invalid_response", Message: "observation target does not match the request", Outcome: "unknown"}
	}
	counts := make(map[string]int, len(snapshot.Elements))
	for index := range snapshot.Elements {
		element := &snapshot.Elements[index]
		if element.ElementID == "" || element.WindowID == nil || *element.WindowID != windowID {
			return Observation{}, &OperationError{Code: "computer_invalid_response", Message: "observation contains an invalid element target", Outcome: "unknown"}
		}
		counts[element.ElementID]++
	}
	for index := range snapshot.Elements {
		element := &snapshot.Elements[index]
		if element.Secure || counts[element.ElementID] > 1 {
			element.Actions = nil
		} else {
			valid := element.Actions[:0]
			for _, action := range element.Actions {
				if validAction(action) {
					valid = append(valid, action)
				}
			}
			element.Actions = valid
		}
	}
	return snapshot, nil
}

func validAction(action string) bool {
	switch action {
	case ActionPress, ActionSetValue, ActionSelect, ActionSubmit, ActionFocus, ActionSelectText, ActionInsertText, ActionPaste:
		return true
	default:
		return false
	}
}

func validateSessionID(sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return invalid("sessionID is required")
	}
	return nil
}

func validateTarget(sessionID, appID string, windowID uint32) error {
	if err := validateApp(sessionID, appID); err != nil {
		return err
	}
	if windowID == 0 {
		return invalid("windowID is required")
	}
	return nil
}

func validateApp(sessionID, appID string) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	if strings.TrimSpace(appID) == "" {
		return invalid("appID is required")
	}
	if len(appID) > MaxAppIDBytes {
		return invalid("appID is too long")
	}
	return nil
}

func newLaunchID() (string, error) {
	return newRandomID("launch_")
}

func newRandomID(prefix string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("create Computer Use id: %w", err)
	}
	return prefix + hex.EncodeToString(raw), nil
}

func ValidateAppSelection(selection AppSelection) error {
	if selection.PID < 0 {
		return invalid("pid must be positive when provided")
	}
	if selection.AppPath != "" && (!filepath.IsAbs(selection.AppPath) || filepath.Ext(selection.AppPath) != ".app") {
		return invalid("appPath must be an absolute .app path")
	}
	return nil
}

func isKeyboardAction(kind string) bool {
	return kind == ActionPressKey || kind == ActionTypeText || kind == ActionPaste
}

func normalizeKeyboard(action ActionInput) (ActionInput, error) {
	if (action.ElementID != "" && action.Type != ActionPaste) || hasPointerFields(action) {
		return action, invalid("only paste accepts an editor elementID; keyboard input does not accept pointer fields")
	}
	if action.Type == ActionPressKey {
		action.Key = strings.ToLower(action.Key)
		if !supportedPhysicalKey(action.Key) || action.Value != nil {
			return action, invalid("press_key requires a supported physical key and no value; put command/shift/option/control in modifiers")
		}
		seen := map[string]bool{}
		for _, modifier := range action.Modifiers {
			if seen[modifier] || !slices.Contains([]string{"command", "shift", "option", "control"}, modifier) {
				return action, invalid("modifiers must be unique command, shift, option, control")
			}
			seen[modifier] = true
		}
	} else if action.Value == nil || *action.Value == "" || utf8.RuneCountInString(*action.Value) > MaxActionValueCharacters || action.Key != "" || len(action.Modifiers) != 0 {
		return action, invalid("type_text/paste require 1–20000 characters and no key/modifiers")
	}
	return action, nil
}

// Keep the public physical-key contract aligned with the native Helper. Reject
// static key errors while validating the whole batch, before any prefix runs.
func supportedPhysicalKey(key string) bool {
	if len(key) == 1 {
		return key[0] >= 'a' && key[0] <= 'z' || key[0] >= '0' && key[0] <= '9' ||
			strings.ContainsRune("`-=[]\\;',./", rune(key[0]))
	}
	return slices.Contains([]string{
		"enter", "tab", "space", "backspace", "escape", "home", "pageup", "delete", "end", "pagedown",
		"left", "right", "down", "up", "f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12",
	}, key)
}
