package tool

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/store"
)

const attachmentExportToolHint = "Use builtin_attachment_export in Code mode with this attachmentKey: scope=temp allocates an analysis file, or scope=project requires an authorized destination path. Reuse the returned scope/path for file and media tools, or absolutePath for commands; do not guess the attachment's internal filesystem path."

var errAttachmentNotRegular = errors.New("attachment is not a regular file")

// ExportMCPScreenshot copies the original capture to a predictable local root.
// The caller supplies the attachment from the current tool result.
func ExportMCPScreenshot(homeDir, sessionID string, item store.Attachment) (string, error) {
	source, found, err := attachment.NewService(homeDir).Path(sessionID, item.AttachmentKey)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("screenshot attachment does not belong to this session")
	}
	input, _, err := openAttachmentExportSource(homeDir, source)
	if err != nil {
		return "", err
	}
	defer input.Close()

	root, dir, err := home.OpenMCPScreenshots(homeDir, sessionID)
	if err != nil {
		return "", err
	}
	defer root.Close()
	name := filepath.Base(source)
	output, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(output, input)
	if err := errors.Join(copyErr, output.Close()); err != nil {
		_ = root.Remove(name)
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func (r *BuiltinRunner) attachmentExport(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	var args struct {
		Scope         string          `json:"scope"`
		AttachmentKey string          `json:"attachmentKey"`
		Path          json.RawMessage `json:"path"`
		Overwrite     json.RawMessage `json:"overwrite"`
	}
	if err := decodeStructToolArgs(call.Args, &args); err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	args.Scope = strings.TrimSpace(args.Scope)
	var destinationPath string
	var overwrite bool
	switch args.Scope {
	case managedScopeTemp:
		if len(args.Path) != 0 || len(args.Overwrite) != 0 {
			return toolJSONError(out, "invalid_arguments", "scope=temp allocates a unique destination and does not accept path or overwrite")
		}
	case managedScopeProject:
		if len(args.Path) != 0 {
			if err := json.Unmarshal(args.Path, &destinationPath); err != nil {
				return toolJSONError(out, "invalid_arguments", "path must be a string")
			}
		}
		if strings.TrimSpace(destinationPath) == "" {
			return toolJSONError(out, "path_required", "scope=project requires a non-empty destination path")
		}
		if len(args.Overwrite) != 0 {
			if err := json.Unmarshal(args.Overwrite, &overwrite); err != nil {
				return toolJSONError(out, "invalid_arguments", "overwrite must be a boolean")
			}
		}
	default:
		return toolJSONError(out, "invalid_scope", "scope must be project or temp")
	}
	if strings.TrimSpace(call.SessionID) == "" {
		return toolJSONError(out, "session_required", "session id is required to export an attachment")
	}
	attachmentKey := strings.TrimSpace(args.AttachmentKey)
	if attachmentKey == "" {
		return toolJSONError(out, "attachment_required", "attachmentKey is required")
	}
	source, ok, err := r.attachmentExportSource(ctx, call.SessionID, attachmentKey)
	if err != nil {
		return toolJSONError(out, "attachment_resolve_failed", err.Error())
	}
	if !ok {
		return toolJSONError(out, "attachment_not_found", "attachmentKey does not belong to this session")
	}
	input, info, err := openAttachmentExportSource(r.homeDir, source)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return toolJSONError(out, "attachment_not_found", "attachment file does not exist")
		}
		if errors.Is(err, errAttachmentNotRegular) {
			return toolJSONError(out, "attachment_not_regular", err.Error())
		}
		return toolJSONError(out, "attachment_stat_failed", err.Error())
	}
	defer input.Close()
	payload := map[string]any{
		"ok":            true,
		"scope":         args.Scope,
		"attachmentKey": attachmentKey,
	}
	var destinationRoot *os.Root
	var relativePath, cleanupPath string
	replaceTarget := false
	if args.Scope == managedScopeTemp {
		var artifactPath string
		destinationRoot, artifactPath, err = home.OpenSessionArtifacts(r.homeDir, call.SessionID)
		if err != nil {
			return toolJSONError(out, "attachment_export_failed", err.Error())
		}
		defer destinationRoot.Close()
		cleanupPath = "export-" + rand.Text()
		if err := destinationRoot.Mkdir(cleanupPath, 0o700); err != nil {
			return toolJSONError(out, "attachment_export_failed", err.Error())
		}
		relativePath = filepath.Join(cleanupPath, filepath.Base(source))
		payload["path"] = filepath.Join("session-artifacts", filepath.Base(artifactPath), relativePath)
		payload["absolutePath"] = filepath.Join(artifactPath, relativePath)
	} else {
		destination, err := r.resolveFilePath(call, managedScopeProject, destinationPath, true, false, true)
		if err != nil {
			return filePathError(out, managedScopeProject, err)
		}
		if err := prepareFileCopyDestination(destination.target, overwrite); err != nil {
			return fileCopyDestinationError(out, destination.outputPath(), err)
		}
		destinationRoot, err = os.OpenRoot(destination.root)
		if err != nil {
			return toolJSONError(out, "attachment_export_failed", err.Error())
		}
		defer destinationRoot.Close()
		relativePath = destination.rel
		if _, err := destinationRoot.Lstat(relativePath); err == nil {
			if !overwrite {
				return fileCopyDestinationError(out, destination.outputPath(), errFileCopyDestinationExists)
			}
			replaceTarget = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return toolJSONError(out, "attachment_export_failed", err.Error())
		}
		payload = destination.payload(payload)
		payload["absolutePath"] = destination.target
	}
	stagingPath := filepath.Join(filepath.Dir(relativePath), ".export-"+rand.Text())
	outputPath, backupPath := filepath.Join(stagingPath, "new"), filepath.Join(stagingPath, "previous")
	complete := false
	defer func() {
		if !complete && cleanupPath != "" {
			_ = destinationRoot.RemoveAll(cleanupPath)
		}
	}()
	if err := destinationRoot.Mkdir(stagingPath, 0o700); err != nil {
		return toolJSONError(out, "attachment_export_failed", err.Error())
	}
	defer func() {
		// Retain the original destination if rollback or backup cleanup fails.
		if _, err := destinationRoot.Lstat(backupPath); errors.Is(err, os.ErrNotExist) {
			_ = destinationRoot.RemoveAll(stagingPath)
		}
	}()
	output, err := destinationRoot.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return toolJSONError(out, "attachment_export_failed", err.Error())
	}
	written, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return toolJSONError(out, "attachment_export_failed", err.Error())
	}
	if err := installFileCopy(destinationRoot, outputPath, relativePath, backupPath, replaceTarget); err != nil {
		return toolJSONError(out, "attachment_export_failed", err.Error())
	}
	complete = true
	if err := destinationRoot.RemoveAll(backupPath); err != nil {
		payload["warnings"] = []string{fmt.Sprintf("export completed; backup cleanup failed at %s: %v", filepath.Join(destinationRoot.Name(), backupPath), err)}
	}
	payload["bytes"] = written
	out.Ok = true
	out.Content = jsonString(payload)
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = len(payload)
	return out
}

type attachmentExportMessageSource interface {
	ListMessages(context.Context, string, int) ([]*store.Message, error)
}

func (r *BuiltinRunner) attachmentExportSource(ctx context.Context, sessionID, key string) (string, bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	service := attachment.NewService(r.homeDir)
	const draftPrefix = "sessions/" + attachment.DraftSessionID + "/blobs/"
	if !strings.HasPrefix(key, draftPrefix) && sessionID != attachment.DraftSessionID {
		return service.Path(sessionID, key)
	}
	name, draft := strings.CutPrefix(key, draftPrefix)
	if !draft || name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", false, nil
	}
	// A draft blob has no session in its key. Its current canonical reference,
	// including the temp origin, is the authority to export it for this session.
	history, ok := r.history.(attachmentExportMessageSource)
	if !ok {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	messages, err := history.ListMessages(ctx, sessionID, 0)
	if err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	for _, message := range messages {
		if message == nil || message.SessionID != sessionID {
			continue
		}
		for _, item := range store.AttachmentsFromParts(message.Parts) {
			if item.Origin == attachment.OriginTemp && item.AttachmentKey == key {
				return service.Path(attachment.DraftSessionID, key)
			}
		}
	}
	return "", false, nil
}

// Open the owned attachment through a confined root and reject symlinks at any
// component, including a session/blob directory replaced by another directory.
func openAttachmentExportSource(homeDir, source string) (*os.File, os.FileInfo, error) {
	relative, err := filepath.Rel(homeDir, source)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, nil, errors.New("attachment path escapes home")
	}
	root, err := os.OpenRoot(homeDir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	var prefix string
	for _, component := range strings.Split(filepath.Dir(relative), string(filepath.Separator)) {
		prefix = filepath.Join(prefix, component)
		info, err := root.Lstat(prefix)
		if err != nil {
			return nil, nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, errors.New("attachment path must not contain symlinks")
		}
	}
	return openRegularAttachment(root, relative)
}

func openRegularAttachment(root *os.Root, relative string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(relative)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errAttachmentNotRegular
	}
	input, err := root.Open(relative)
	if err != nil {
		return nil, nil, err
	}
	opened, err := input.Stat()
	if err != nil || !os.SameFile(info, opened) {
		input.Close()
		return nil, nil, errors.New("attachment changed while opening")
	}
	return input, opened, nil
}
