package importer

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jdeepd/arcxp-media/internal/config"
)

// importErrorReport summarizes completion status and per-file errors detected in
// a VIP media import log and any referenced VIP error log / JSON export files.
type importErrorReport struct {
	FinalStatus      string   // last "Status: <STATE>" reported by VIP CLI (uppercased, e.g. COMPLETED, FAILED, ABORTED)
	SawCompleted     bool     // true when VIP CLI confirmed completion (Status: COMPLETED or completed with errors)
	ImportedFiles    int      // last X from "Imported Files: X/Y"
	TotalFiles       int      // last Y from "Imported Files: X/Y"
	ReportedFailures int      // highest non-zero failure count reported by VIP CLI
	FailedDestRels   []string // deduplicated, normalized dest_rel paths that failed
	HasUnknownErrors bool     // true if error artifacts existed without parseable file paths
	ErrorFiles       []string // referenced VIP error log / JSON file paths inspected
}

func (r importErrorReport) isCompleted() bool {
	if r.FinalStatus == "FAILED" || r.FinalStatus == "ABORTED" || r.FinalStatus == "CANCELLED" {
		return false
	}
	return r.SawCompleted
}

func (r importErrorReport) hasErrors() bool {
	return r.ReportedFailures > 0 || len(r.FailedDestRels) > 0 || r.HasUnknownErrors
}

var (
	// Strips ANSI CSI escape sequences emitted by VIP CLI (chalk / single-line-log).
	reANSI = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

	// Matches VIP CLI overall status lines, e.g.:
	//   "Status: COMPLETED ✓ : The imported files should be visible on your App"
	//   "Status: Aborted ⚠️"
	//   "Status: FAILED ✕"
	reStatusLine = regexp.MustCompile(`(?i)\bStatus\s*:\s*([A-Z_]+)\b`)

	// Matches VIP CLI progress summary: "Imported Files: 45/50 - 90%"
	reImportedFiles = regexp.MustCompile(`(?i)\bImported\s+Files\s*:\s*(\d+)\s*/\s*(\d+)\b`)

	// Matches VIP CLI summary lines such as:
	//   "Files failed: 3"
	//   "Failed files: 3"
	//   "Total files failed: 3"
	//   "3 files failed"
	//   "3 file(s) failed"
	//   "5 error(s) were found. File import errors report link expired."
	reFailedAfter       = regexp.MustCompile(`(?i)\b(?:(?:total\s+)?(?:files?\s+failed|failed\s+files?|import\s+errors?|file\s+errors?))\s*[:=]\s*(\d+)\b`)
	reFailedBefore      = regexp.MustCompile(`(?i)\b(\d+)\s+files?\s+failed\b`)
	reReportLinkExpired = regexp.MustCompile(`(?i)\b(\d+)\s+error\(s\)\s+were\s+found\b`)

	// Matches error log file paths printed by VIP CLI, including VIP-CLI 4.0.8 wording:
	//   "All errors have been exported to /work/media-import-app-123.json"
	//   "Error log saved to: /path/to/media-import-error-log-123.txt"
	//   "File errors exported to: /path/to/media-import-errors-123.json"
	reSavedErrorFile = regexp.MustCompile(`(?i)(?:all\s+errors?|error\s+log|file\s+errors?|errors?)\s+(?:have\s+been\s+|has\s+been\s+|were\s+|was\s+)?(?:saved|exported|written)\s+to\s*[:=]?\s*["']?([^\s"']+?\.(?:json|txt|log))["']?`)

	// Matches summary warnings indicating errors occurred even without a local error file.
	reCompletedWithErrors  = regexp.MustCompile(`(?i)\bcompleted\s+with\s+errors?\b`)
	reErrorReportGenerated = regexp.MustCompile(`(?i)error\s+report\s+file\s+has\s+been\s+generated`)
	reCouldNotExport       = regexp.MustCompile(`(?i)could\s+not\s+(?:export|download)\s+(?:import\s+)?errors?`)

	// Matches inline upload paths in error lines and VIP-CLI TXT error file headers.
	reUploadPath  = regexp.MustCompile(`(?:https?://[^\s"'<>]+/)?(?:wp-content/)?uploads/([^\s"'<>:,;]+)`)
	reTXTFileName = regexp.MustCompile(`(?i)^File\s+Name\s*:\s*(.+)$`)
)

// inspectImportLog parses the captured VIP CLI stdout/stderr log and any error
// report files referenced inside it to verify completion and detect per-file
// failures even when the vip CLI exited with status 0.
func inspectImportLog(logPath string) (importErrorReport, error) {
	var rep importErrorReport
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return rep, fmt.Errorf("read import log %q: %w", logPath, err)
	}

	destSet := make(map[string]bool)
	errFileSet := make(map[string]bool)
	completedWithErrors := false

	addDest := func(rawPath string) {
		norm := normalizeImportDestRel(rawPath)
		if norm != "" {
			destSet[norm] = true
		}
	}

	// Normalize CR-delimited progress updates (e.g. single-line-log) into lines.
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	scanner := bufio.NewScanner(strings.NewReader(normalized))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(reANSI.ReplaceAllString(scanner.Text(), ""))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		if m := reStatusLine.FindStringSubmatch(line); len(m) == 2 {
			st := strings.ToUpper(strings.TrimSpace(m[1]))
			rep.FinalStatus = st
			if st == "COMPLETED" {
				rep.SawCompleted = true
			}
		}
		if m := reImportedFiles.FindStringSubmatch(line); len(m) == 3 {
			if proc, e1 := strconv.Atoi(m[1]); e1 == nil {
				if tot, e2 := strconv.Atoi(m[2]); e2 == nil {
					rep.ImportedFiles = proc
					rep.TotalFiles = tot
				}
			}
		}

		for _, m := range reFailedAfter.FindAllStringSubmatch(line, -1) {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > rep.ReportedFailures {
				rep.ReportedFailures = n
			}
		}
		for _, m := range reFailedBefore.FindAllStringSubmatch(line, -1) {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > rep.ReportedFailures {
				rep.ReportedFailures = n
			}
		}
		for _, m := range reReportLinkExpired.FindAllStringSubmatch(line, -1) {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n > rep.ReportedFailures {
				rep.ReportedFailures = n
			}
			rep.HasUnknownErrors = true
		}
		matchedErrFile := false
		for _, m := range reSavedErrorFile.FindAllStringSubmatch(line, -1) {
			matchedErrFile = true
			p := strings.TrimSpace(m[1])
			if p != "" && !errFileSet[p] {
				errFileSet[p] = true
				rep.ErrorFiles = append(rep.ErrorFiles, p)
			}
		}
		if reCompletedWithErrors.MatchString(line) {
			completedWithErrors = true
			rep.SawCompleted = true
		}
		if reErrorReportGenerated.MatchString(line) || reCouldNotExport.MatchString(line) {
			rep.HasUnknownErrors = true
		}

		// Extract upload paths from explicit error/failed lines in stdout/stderr
		// (skip lines announcing the saved error log file path itself).
		if !matchedErrFile {
			lower := strings.ToLower(line)
			if strings.Contains(lower, "error") || strings.Contains(lower, "fail") {
				for _, m := range reUploadPath.FindAllStringSubmatch(line, -1) {
					addDest(m[1])
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return rep, fmt.Errorf("scan import log %q: %w", logPath, err)
	}

	// On completed imports where VIP reported Imported Files: X/Y with X < Y,
	// ensure the missing files are counted as failures.
	if rep.isCompleted() && rep.TotalFiles > 0 && rep.ImportedFiles < rep.TotalFiles {
		if diff := rep.TotalFiles - rep.ImportedFiles; diff > rep.ReportedFailures {
			rep.ReportedFailures = diff
		}
	}

	// Inspect any VIP error files referenced in stdout/stderr.
	for _, ef := range rep.ErrorFiles {
		filePaths, unknown, parseErr := parseVIPErrorFile(ef)
		if parseErr != nil {
			// Referenced error artifact could not be read/parsed: fail closed.
			rep.HasUnknownErrors = true
			continue
		}
		if unknown {
			rep.HasUnknownErrors = true
		}
		for _, p := range filePaths {
			addDest(p)
		}
	}

	if len(destSet) > 0 {
		rep.FailedDestRels = make([]string, 0, len(destSet))
		for p := range destSet {
			rep.FailedDestRels = append(rep.FailedDestRels, p)
		}
		sort.Strings(rep.FailedDestRels)
	} else if completedWithErrors {
		rep.HasUnknownErrors = true
	}
	return rep, nil
}

// parseVIPErrorFile parses a VIP CLI JSON or text error log file.
// Returns normalized dest_rel paths, whether non-empty unparsed error content existed, and any read error.
func parseVIPErrorFile(path string) ([]string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, true, err
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "[]" || trimmed == "{}" {
		return nil, false, nil
	}

	if strings.EqualFold(filepath.Ext(path), ".json") || strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		paths, count, ok := parseVIPErrorJSON([]byte(trimmed))
		if !ok {
			return nil, true, nil
		}
		if count > 0 && len(paths) < count {
			return paths, true, nil
		}
		return paths, false, nil
	}

	// Plain-text VIP error log: extract File Name: headers and uploads/... paths.
	var paths []string
	var contentLines int
	sc := bufio.NewScanner(strings.NewReader(trimmed))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if m := reTXTFileName.FindStringSubmatch(line); len(m) == 2 {
			val := strings.TrimSpace(m[1])
			if val != "" && !strings.EqualFold(val, "N/A") {
				if norm := normalizeImportDestRel(val); norm != "" {
					paths = append(paths, norm)
					continue
				}
			}
		}
		matches := reUploadPath.FindAllStringSubmatch(line, -1)
		if len(matches) > 0 {
			for _, m := range matches {
				if norm := normalizeImportDestRel(m[1]); norm != "" {
					paths = append(paths, norm)
				}
			}
		} else {
			contentLines++
		}
	}
	// If the error log had text lines with no recognizable upload paths, mark unknown so we fail closed.
	return paths, len(paths) == 0 && contentLines > 0, nil
}

// parseVIPErrorJSON handles the common JSON structures emitted by `vip import media --exportFileErrorsToJson`:
//   - Array of strings: ["uploads/myorg/A.jpg", ...]
//   - Array of objects: [{"file": "uploads/...", "error": "..."}, {"path": "..."}, {"url": "..."}]
//   - Wrapper object: {"errors": [...]} / {"failedFiles": [...]} / {"files": [...]}
//   - Map of filePath -> error message: {"uploads/myorg/A.jpg": "invalid file"}
func parseVIPErrorJSON(data []byte) (paths []string, entryCount int, ok bool) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, 0, false
	}

	extractList := func(list []any) {
		for _, item := range list {
			entryCount++
			switch v := item.(type) {
			case string:
				if norm := normalizeImportDestRel(v); norm != "" {
					paths = append(paths, norm)
				}
			case map[string]any:
				if p := extractPathFromObj(v); p != "" {
					paths = append(paths, p)
				}
			}
		}
	}

	switch v := raw.(type) {
	case []any:
		extractList(v)
		return paths, entryCount, true
	case map[string]any:
		for _, key := range []string{"errors", "failedFiles", "failed_files", "files", "fileErrors"} {
			if sub, exists := v[key]; exists {
				if arr, isArr := sub.([]any); isArr {
					extractList(arr)
					return paths, entryCount, true
				}
			}
		}
		// Fallback: map of path -> error description.
		for k, val := range v {
			entryCount++
			if norm := normalizeImportDestRel(k); norm != "" {
				paths = append(paths, norm)
			} else if m, isMap := val.(map[string]any); isMap {
				if p := extractPathFromObj(m); p != "" {
					paths = append(paths, p)
				}
			}
		}
		return paths, entryCount, true
	default:
		return nil, 0, false
	}
}

func extractPathFromObj(obj map[string]any) string {
	for _, k := range []string{"file", "filePath", "file_path", "path", "filename", "fileName", "file_name", "mediaFile", "url", "source", "dest_rel"} {
		if val, ok := obj[k]; ok {
			if s, isStr := val.(string); isStr {
				if norm := normalizeImportDestRel(s); norm != "" {
					return norm
				}
			}
		}
	}
	return ""
}

// normalizeImportDestRel converts a VIP error entry (full URL, wp-content/uploads/...,
// uploads/..., or relative dest_rel) into the placements.dest_rel format.
func normalizeImportDestRel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Path
		}
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimLeft(s, "/")
	if idx := strings.Index(s, "wp-content/uploads/"); idx >= 0 {
		s = s[idx+len("wp-content/uploads/"):]
	} else if strings.HasPrefix(s, "uploads/") {
		s = strings.TrimPrefix(s, "uploads/")
	}
	s = config.SafeRelPath(s)
	return s
}
