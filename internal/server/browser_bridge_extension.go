package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/colabhive/colabhive/internal/browserbridge"
)

func (s *Server) handleExportBrowserBridgeExtension(w http.ResponseWriter, r *http.Request) {
	if s.isCloudMode() {
		writeJSONError(w, http.StatusBadRequest, "local extension folder export is disabled in cloud mode; download the extension zip instead")
		return
	}
	var req struct {
		OpenFolder *bool `json:"open_folder,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	openFolder := true
	if req.OpenFolder != nil {
		openFolder = *req.OpenFolder
	}

	s.browserHostMu.Lock()
	destDir := strings.TrimSpace(s.browserExtExportDir)
	opener := s.browserExtDirOpener
	s.browserHostMu.Unlock()

	if destDir == "" {
		var err error
		destDir, err = browserbridge.DefaultExtensionExportDir()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to resolve extension export directory")
			return
		}
	}
	res, err := browserbridge.ExportExtensionToDir(destDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to export browser extension: %v", err))
		return
	}
	if openFolder {
		if opener == nil {
			opener = browserbridge.OpenDirectoryInFileManager
		}
		if err := opener(res.Path); err == nil {
			res.Opened = true
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDownloadBrowserBridgeExtension(w http.ResponseWriter, r *http.Request) {
	zipBytes, ver, err := browserbridge.BuildExtensionZip()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to package browser extension: %v", err))
		return
	}
	fileName := "colabhive-browser-extension.zip"
	if ver != "" {
		safeVer := strings.Map(func(r rune) rune {
			if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '.' || r == '-' {
				return r
			}
			return -1
		}, ver)
		if safeVer != "" {
			fileName = "colabhive-browser-extension-v" + safeVer + ".zip"
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fileName))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(zipBytes)
}
