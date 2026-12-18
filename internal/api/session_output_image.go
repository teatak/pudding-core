package api

import (
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/home"
)

// A local agent can produce an image in its chat's private working directory
// even when the chat has no project. Previewing it grants no workspace access.
func (s *Server) getSessionOutputImage(c *cart.Context) error {
	sessionID, _ := c.Param("id")
	session, err := s.store.GetSession(c.Request.Context(), sessionID)
	if err != nil {
		return s.fail(c, err)
	}
	path := filepath.FromSlash(c.Request.URL.Query().Get("path"))
	if filepath.IsAbs(path) {
		// Old chat links contain the CLI's original absolute path. Only
		// translate this session's prefix; open the file under the new root.
		absolute := path
		path, err = filepath.Rel(home.SessionWorkspacePath(s.home, session.ID), absolute)
		if err != nil || !filepath.IsLocal(path) {
			paths, readErr := home.WorkspacePreviousPaths(s.home, session.ID)
			if readErr != nil {
				return s.fail(c, readErr)
			}
			for previous, prefix := range paths {
				if rel, relErr := filepath.Rel(previous, absolute); relErr == nil && filepath.IsLocal(rel) {
					path, err = filepath.Join(prefix, rel), nil
					break
				}
			}
		}
	}
	if err != nil || !filepath.IsLocal(path) || filepath.Clean(path) == "." {
		return projectFileError(c, http.StatusForbidden, "outside_session_workspace")
	}
	root, err := home.OpenSessionWorkspace(s.home, session.ID)
	if err != nil {
		return sessionOutputOpenError(c, err)
	}
	defer root.Close()
	file, info, err := attachment.OpenRegularFile(root, path)
	if err != nil {
		return sessionOutputOpenError(c, err)
	}
	defer file.Close()
	if info.Size() > projectResourceMaxBytes {
		return projectFileError(c, http.StatusRequestEntityTooLarge, "project_file_too_large")
	}
	var header [512]byte
	n, err := file.ReadAt(header[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return s.fail(c, err)
	}
	contentType := sessionOutputImageType(path, header[:n], file)
	if contentType == "" {
		return projectFileError(c, http.StatusUnsupportedMediaType, "project_resource_not_previewable")
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Type", contentType)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	http.ServeContent(c.Response, c.Request, filepath.Base(path), info.ModTime(), file)
	return nil
}

func sessionOutputOpenError(c *cart.Context, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return projectFileError(c, http.StatusNotFound, "project_file_not_found")
	}
	if errors.Is(err, attachment.ErrNotRegular) {
		return projectFileError(c, http.StatusUnsupportedMediaType, "project_file_not_regular")
	}
	return projectFileError(c, http.StatusForbidden, "path_not_authorized")
}

func sessionOutputImageType(path string, header []byte, file *os.File) string {
	if mime := http.DetectContentType(header); strings.HasPrefix(mime, "image/") {
		return mime
	}
	// net/http does not recognize AVIF's brand box or SVG's XML root element.
	if len(header) >= 16 && string(header[4:8]) == "ftyp" {
		size := min(uint32(len(header)), binary.BigEndian.Uint32(header[:4]))
		for i := uint32(8); i+4 <= size; i += 4 {
			if brand := string(header[i : i+4]); i != 12 && (brand == "avif" || brand == "avis") {
				return "image/avif"
			}
		}
	}
	if strings.EqualFold(filepath.Ext(path), ".svg") {
		decoder := xml.NewDecoder(io.NewSectionReader(file, 0, projectResourceMaxBytes))
		for {
			token, err := decoder.Token()
			if err != nil {
				break
			}
			if root, ok := token.(xml.StartElement); ok {
				if root.Name.Local == "svg" && (root.Name.Space == "" || root.Name.Space == "http://www.w3.org/2000/svg") {
					return "image/svg+xml"
				}
				break
			}
		}
	}
	return ""
}
