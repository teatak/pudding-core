package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/projectgit"
)

const projectGitDiffMaxBytes = 2 << 20

type projectGitStatusView struct {
	Revision        string                  `json:"revision,omitempty"`
	RootID          string                  `json:"rootID"`
	Available       bool                    `json:"available"`
	Head            string                  `json:"head,omitempty"`
	Branch          string                  `json:"branch,omitempty"`
	Upstream        string                  `json:"upstream,omitempty"`
	Detached        bool                    `json:"detached"`
	Ahead           int                     `json:"ahead"`
	Behind          int                     `json:"behind"`
	Clean           bool                    `json:"clean"`
	Files           []projectgit.StatusFile `json:"files"`
	FileCount       int                     `json:"fileCount"`
	StagedCount     int                     `json:"stagedCount"`
	UnstagedCount   int                     `json:"unstagedCount"`
	UntrackedCount  int                     `json:"untrackedCount"`
	ConflictedCount int                     `json:"conflictedCount"`
}

type projectGitDiffView struct {
	RootID       string `json:"rootID"`
	Path         string `json:"path"`
	OriginalPath string `json:"originalPath,omitempty"`
	Staged       bool   `json:"staged"`
	OldContent   string `json:"oldContent"`
	NewContent   string `json:"newContent"`
	Binary       bool   `json:"binary"`
	TooLarge     bool   `json:"tooLarge"`
}

type projectGitRootReq struct {
	RootID string `json:"rootID"`
}

type projectGitPathsReq struct {
	RootID string   `json:"rootID"`
	Paths  []string `json:"paths"`
}

type projectGitCommitReq struct {
	ClientRequestID  string `json:"clientRequestID"`
	ExpectedRevision string `json:"expectedRevision"`
	RootID           string `json:"rootID"`
	Message          string `json:"message"`
	StageAll         bool   `json:"stageAll"`
}

type projectGitGenerateCommitMessageReq struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	RootID   string `json:"rootID"`
	Language string `json:"language,omitempty"`
}

type projectGitGenerateCommitMessageResp struct {
	Message string `json:"message"`
}

type projectGitBranchReq struct {
	ClientRequestID  string `json:"clientRequestID"`
	ExpectedRevision string `json:"expectedRevision"`
	RootID           string `json:"rootID"`
	Name             string `json:"name"`
}

type projectGitBranchesView struct {
	RootID   string              `json:"rootID"`
	Branches []projectgit.Branch `json:"branches"`
}

func (s *Server) getProjectGitStatus(c *cart.Context) error {
	_, roots, ok := s.sessionWorkspace(c)
	if !ok {
		return nil
	}
	root, ok := projectRootByID(roots, strings.TrimSpace(c.Request.URL.Query().Get("rootID")))
	if !ok {
		return projectFileError(c, http.StatusBadRequest, "invalid_project_root")
	}
	repo, err := projectgit.Discover(c.Request.Context(), root.Path)
	if err != nil {
		if projectgit.ErrorCode(err) == projectgit.CodeNotRepository {
			c.JSON(http.StatusOK, projectGitStatusView{
				RootID: root.ID, Available: false, Clean: true, Files: []projectgit.StatusFile{},
			})
			return nil
		}
		return projectGitError(c, err)
	}
	status, err := projectgit.ReadStatus(c.Request.Context(), repo)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) initializeProjectGit(c *cart.Context) error {
	var req projectGitRootReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, ok := s.projectGitRoot(c, req.RootID)
	if !ok {
		return nil
	}
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{root.Path})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	repo, err := projectgit.Initialize(c.Request.Context(), root.Path)
	if err != nil {
		return projectGitError(c, err)
	}
	status, err := projectgit.ReadStatus(c.Request.Context(), repo)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) stageProjectGit(c *cart.Context) error {
	return s.mutateProjectGitPaths(c, projectgit.Stage)
}

func (s *Server) unstageProjectGit(c *cart.Context) error {
	return s.mutateProjectGitPaths(c, projectgit.Unstage)
}

func (s *Server) discardProjectGit(c *cart.Context) error {
	return s.mutateProjectGitPaths(c, projectgit.Discard)
}

func (s *Server) mutateProjectGitPaths(
	c *cart.Context,
	operation func(context.Context, projectgit.Repository, []string) (projectgit.Status, error),
) error {
	var req projectGitPathsReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{repo.Root})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	status, err := operation(c.Request.Context(), repo, req.Paths)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) commitProjectGit(c *cart.Context) error {
	var req projectGitCommitReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}
	sessionID, _ := c.Param("id")
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{repo.Root})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	status, err := projectgit.CommitOnce(c.Request.Context(), repo, req.Message, req.StageAll, projectgit.MutationRequest{ID: req.ClientRequestID, Scope: sessionID, ExpectedRevision: req.ExpectedRevision})
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) generateProjectGitCommitMessage(c *cart.Context) error {
	var req projectGitGenerateCommitMessageReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	if strings.TrimSpace(req.Provider) == "" || strings.TrimSpace(req.Model) == "" {
		return badRequest(c, "select a provider and model to generate a commit message")
	}
	_, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}

	status, err := projectgit.ReadStatus(c.Request.Context(), repo)
	if err != nil {
		return projectGitError(c, err)
	}
	if len(status.Files) == 0 {
		c.JSON(http.StatusOK, projectGitGenerateCommitMessageResp{Message: ""})
		return nil
	}

	var diffBuilder strings.Builder
	hasStaged := status.Staged > 0

	patch, err := projectgit.ReadPatchDiff(c.Request.Context(), repo, hasStaged, projectGitDiffMaxBytes)
	if err != nil {
		return projectGitError(c, err)
	}
	diffBuilder.WriteString(patch.Patch)

	if !hasStaged {
		var untrackedFiles []string
		for _, f := range status.Files {
			if f.Kind == "untracked" {
				untrackedFiles = append(untrackedFiles, f.Path)
			}
		}
		if len(untrackedFiles) > 0 {
			if diffBuilder.Len() > 0 {
				diffBuilder.WriteString("\n\n")
			}
			diffBuilder.WriteString("Untracked new files:\n")
			for _, p := range untrackedFiles {
				diffBuilder.WriteString("? " + p + "\n")
			}
		}
	}

	diffText := strings.TrimSpace(diffBuilder.String())
	if diffText == "" {
		c.JSON(http.StatusOK, projectGitGenerateCommitMessageResp{Message: ""})
		return nil
	}

	message, err := s.engine.GenerateCommitMessage(c.Request.Context(), req.Provider, req.Model, diffText, req.Language)
	if errors.Is(err, engine.ErrLocalAgentDesktop) {
		return localAgentFailure(c, err)
	}
	if errors.Is(err, engine.ErrNoModel) {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "no_model", "detail": err.Error()})
		return nil
	}
	if err != nil {
		return s.fail(c, err)
	}

	c.JSON(http.StatusOK, projectGitGenerateCommitMessageResp{Message: message})
	return nil
}

func (s *Server) listProjectGitBranches(c *cart.Context) error {
	root, repo, ok := s.projectGitRepository(c, c.Request.URL.Query().Get("rootID"))
	if !ok {
		return nil
	}
	branches, err := projectgit.ListBranches(c.Request.Context(), repo)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitBranchesView{RootID: root.ID, Branches: branches})
	return nil
}

func (s *Server) createProjectGitBranch(c *cart.Context) error {
	var req projectGitBranchReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}
	sessionID, _ := c.Param("id")
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{repo.Root})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	status, err := projectgit.CreateBranchOnce(c.Request.Context(), repo, req.Name, projectgit.MutationRequest{
		ID: req.ClientRequestID, Scope: sessionID, ExpectedRevision: req.ExpectedRevision,
	})
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) switchProjectGitBranch(c *cart.Context) error {
	return s.mutateProjectGitBranch(c, projectgit.SwitchBranch)
}

func (s *Server) renameProjectGitBranch(c *cart.Context) error {
	return s.mutateProjectGitBranch(c, projectgit.RenameCurrentBranch)
}

func (s *Server) deleteProjectGitBranch(c *cart.Context) error {
	return s.mutateProjectGitBranch(c, projectgit.DeleteBranch)
}

func (s *Server) mutateProjectGitBranch(
	c *cart.Context,
	operation func(context.Context, projectgit.Repository, string) (projectgit.Status, error),
) error {
	var req projectGitBranchReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{repo.Root})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	status, err := operation(c.Request.Context(), repo, req.Name)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) syncProjectGit(c *cart.Context) error {
	return s.mutateProjectGitRoot(c, projectgit.Sync)
}

func (s *Server) publishProjectGit(c *cart.Context) error {
	return s.mutateProjectGitRoot(c, projectgit.Publish)
}

func (s *Server) mutateProjectGitRoot(
	c *cart.Context,
	operation func(context.Context, projectgit.Repository) (projectgit.Status, error),
) error {
	var req projectGitRootReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	root, repo, ok := s.projectGitRepository(c, req.RootID)
	if !ok {
		return nil
	}
	release, err := s.acquireWorkspaceWrite(c.Request.Context(), []string{repo.Root})
	if err != nil {
		return s.fail(c, err)
	}
	defer release()
	status, err := operation(c.Request.Context(), repo)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitStatusResponse(root.ID, status))
	return nil
}

func (s *Server) projectGitRoot(c *cart.Context, rootID string) (projectRootView, bool) {
	_, roots, ok := s.sessionWorkspace(c)
	if !ok {
		return projectRootView{}, false
	}
	root, ok := projectRootByID(roots, strings.TrimSpace(rootID))
	if !ok {
		_ = projectFileError(c, http.StatusBadRequest, "invalid_project_root")
		return projectRootView{}, false
	}
	return root, true
}

func (s *Server) projectGitRepository(c *cart.Context, rootID string) (projectRootView, projectgit.Repository, bool) {
	root, ok := s.projectGitRoot(c, rootID)
	if !ok {
		return projectRootView{}, projectgit.Repository{}, false
	}
	repo, err := projectgit.Discover(c.Request.Context(), root.Path)
	if err != nil {
		_ = projectGitError(c, err)
		return projectRootView{}, projectgit.Repository{}, false
	}
	return root, repo, true
}

func projectGitStatusResponse(rootID string, status projectgit.Status) projectGitStatusView {
	files := status.Files
	if files == nil {
		files = []projectgit.StatusFile{}
	}
	return projectGitStatusView{
		RootID: rootID, Available: true, Revision: status.Revision,
		Head: status.Head, Branch: status.Branch, Upstream: status.Upstream,
		Detached: status.Detached, Ahead: status.Ahead, Behind: status.Behind,
		Clean: len(files) == 0, Files: files, FileCount: len(files),
		StagedCount: status.Staged, UnstagedCount: status.Unstaged,
		UntrackedCount: status.Untracked, ConflictedCount: status.Conflicted,
	}
}

func (s *Server) getProjectGitDiff(c *cart.Context) error {
	_, roots, ok := s.sessionWorkspace(c)
	if !ok {
		return nil
	}
	root, ok := projectRootByID(roots, strings.TrimSpace(c.Request.URL.Query().Get("rootID")))
	if !ok {
		return projectFileError(c, http.StatusBadRequest, "invalid_project_root")
	}
	repo, err := projectgit.Discover(c.Request.Context(), root.Path)
	if err != nil {
		return projectGitError(c, err)
	}
	staged, err := strconv.ParseBool(c.Request.URL.Query().Get("staged"))
	if err != nil {
		return projectFileError(c, http.StatusBadRequest, "invalid_git_diff_scope")
	}
	diff, err := projectgit.ReadFileDiff(
		c.Request.Context(), repo, c.Request.URL.Query().Get("path"), staged, projectGitDiffMaxBytes,
	)
	if err != nil {
		return projectGitError(c, err)
	}
	c.JSON(http.StatusOK, projectGitDiffView{
		RootID: root.ID, Path: diff.Path, OriginalPath: diff.OriginalPath, Staged: diff.Staged,
		OldContent: diff.OldContent, NewContent: diff.NewContent, Binary: diff.Binary, TooLarge: diff.TooLarge,
	})
	return nil
}

func projectGitError(c *cart.Context, err error) error {
	var gitErr *projectgit.Error
	if !errors.As(err, &gitErr) {
		return projectFileError(c, http.StatusInternalServerError, "git_operation_failed")
	}
	switch gitErr.Code {
	case projectgit.CodeInvalidRequest, projectgit.CodeInvalidBranch:
		return projectFileError(c, http.StatusBadRequest, gitErr.Code)
	case projectgit.CodeStateConflict, projectgit.CodeRequestConflict, projectgit.CodeBranchDeleteFailed:
		return projectFileError(c, http.StatusConflict, gitErr.Code)
	case projectgit.CodeCommitMessageRequired:
		return projectFileError(c, http.StatusBadRequest, gitErr.Code)
	case projectgit.CodeConflicts, projectgit.CodeNoStagedChanges, projectgit.CodeNoUpstream:
		return projectFileError(c, http.StatusConflict, gitErr.Code)
	case projectgit.CodeInvalidPath:
		return projectFileError(c, http.StatusForbidden, gitErr.Code)
	case projectgit.CodeNotRepository:
		return projectFileError(c, http.StatusNotFound, gitErr.Code)
	case projectgit.CodeRepositoryOutsideRoot:
		return projectFileError(c, http.StatusForbidden, gitErr.Code)
	case projectgit.CodeGitUnavailable:
		return projectFileError(c, http.StatusServiceUnavailable, gitErr.Code)
	case projectgit.CodeRemoteUnavailable:
		return projectFileError(c, http.StatusUnprocessableEntity, gitErr.Code)
	case projectgit.CodePublishFailed, projectgit.CodeSyncFailed:
		return projectFileError(c, http.StatusBadGateway, gitErr.Code)
	case projectgit.CodeTimedOut:
		return projectFileError(c, http.StatusGatewayTimeout, gitErr.Code)
	default:
		return projectFileError(c, http.StatusInternalServerError, gitErr.Code)
	}
}
