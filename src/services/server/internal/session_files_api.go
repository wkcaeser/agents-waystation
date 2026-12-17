package internal

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// sessionFile is one file referenced by a file-producing tool call. The path is
// absolute and relative paths are resolved against the session cwd.
type sessionFile struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	TurnID    string `json:"turnId,omitempty"`
	TurnIndex int64  `json:"turnIndex,omitempty"`
}

var patchFilePattern = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update) File: (.+)$`)

var diffFilePattern = regexp.MustCompile(`(?m)^\+\+\+ b/(.+)$`)
var shellCDPattern = regexp.MustCompile(`(?:^|[;&|]\s*)cd\s+(?:"([^"]+)"|'([^']+)'|([^\s;&|]+))`)
var shellPathPattern = regexp.MustCompile(`(?:[A-Za-z]:)?(?:/|\.{1,2}/)?(?:[\w@.+~-]+/)+[\w@.+~-]+\.[A-Za-z0-9]{1,8}`)
var shellFileExtension = regexp.MustCompile(`\.[A-Za-z0-9]{1,8}$`)
var shellIgnoredExtensions = map[string]struct{}{".log": {}, ".lock": {}, ".map": {}, ".tmp": {}, ".tar": {}, ".gz": {}, ".crt": {}, ".env": {}, ".pem": {}, ".key": {}}
var shellIgnoredSegments = []string{"/node_modules/", "/.git/", "/dist/", "/target/", "/build/", "/.cache/"}

var filePathKeys = map[string]struct{}{
	"file_path": {}, "filepath": {}, "path": {}, "absolute_path": {}, "target_file": {},
	"notebook_path": {}, "output_path": {}, "destination": {}, "dest": {}, "filename": {},
}

var fileContentKeys = map[string]struct{}{
	"content": {}, "new_string": {}, "old_string": {}, "new_str": {}, "old_str": {},
	"patch": {}, "diff": {}, "text": {}, "code": {},
}

// fileProducingTools covers the writer/editor names used by Claude Code,
// Codex, DSH, ACP agents and generic MCP file tools. Matching is case-insensitive
// and substring-based so names like "write_file" / "Write" / "mcp__fs__write"
// all qualify.
var shellTools = []string{"bash", "shell", "exec", "terminal", "run_command", "command"}

var fileProducingTools = []string{
	"write", "edit", "multiedit", "multi_edit", "notebookedit", "notebook_edit",
	"apply_patch", "patch", "create_file", "write_file", "replace_file",
	"str_replace_editor", "str_replace_based_edit_tool", "file_edit",
	"insert_text", "append_file", "move_file", "copy_file", "rename_file",
	"create", "replace",
}

func handleSessionFiles(s *Server, w http.ResponseWriter, r *http.Request, user User) {
	sessionID := r.PathValue("id")
	if sessionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "session id is required", false, "")
		return
	}
	session, err := s.store.GetSession(r.Context(), user.ID, sessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "session not found", false, "")
		return
	}
	sessionID = session.ID
	refs, err := s.store.SessionFiles(r.Context(), sessionID, 30)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not load session files", false, "")
		return
	}
	files := make([]sessionFile, 0, len(refs))
	for _, ref := range refs {
		files = append(files, sessionFile{
			Path: ref.Path, Name: filepath.Base(ref.Path), TurnID: ref.TurnID, TurnIndex: int64(ref.TurnIndex),
		})
	}
	// Keep only files that exist and changed during this session. This removes
	// files that shell commands merely read (compose files, lockfiles, wrapper
	// scripts) while retaining generated artifacts and source edits.
	if len(files) > 0 {
		var sessionStart time.Time
		_ = s.store.pool.QueryRow(r.Context(), `SELECT COALESCE(native_created_at, created_at, now())
			FROM agent_sessions WHERE id=$1`, sessionID).Scan(&sessionStart)
		cutoff := sessionStart.Add(-time.Hour).UnixMilli()
		paths := make([]string, 0, len(files))
		for _, file := range files {
			paths = append(paths, file.Path)
		}
		if stats, err := s.statHostFiles(r.Context(), session.HostID, paths); err == nil {
			filtered := files[:0]
			for _, file := range files {
				entry := stats[file.Path]
				if entry == nil || !entry.GetExists() {
					continue
				}
				if entry.GetMtimeUnixMs() > 0 && entry.GetMtimeUnixMs() < cutoff {
					continue
				}
				filtered = append(filtered, file)
			}
			files = filtered
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": files})
}

func extractFilePaths(raw []byte, cwd string) []string {
	var outer struct {
		Body json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil
	}
	var body struct {
		ToolCall json.RawMessage `json:"toolCall"`
	}
	if err := json.Unmarshal(outer.Body, &body); err != nil || len(body.ToolCall) == 0 {
		return nil
	}
	var call struct {
		Name          string `json:"name"`
		ArgumentsJSON string `json:"argumentsJson"`
	}
	if err := json.Unmarshal(body.ToolCall, &call); err != nil {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(call.Name))
	shellTool := shellToolName(name)
	if !fileToolName(name) && !shellTool {
		return nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(call.ArgumentsJSON), &args); err != nil {
		return nil
	}
	var out []string
	hasContent := false
	if shellTool {
		for key, value := range args {
			if !isShellCommandKey(key) {
				continue
			}
			text, ok := value.(string)
			if !ok {
				continue
			}
			for _, path := range extractShellFilePaths(text, cwd) {
				out = append(out, path)
				hasContent = true
			}
		}
	}
	for key, value := range args {
		switch {
		case isFilePathKey(key):
			if text, ok := value.(string); ok {
				if path := normalizeSessionPath(text, cwd); path != "" {
					out = append(out, path)
				}
			}
		case isFileContentKey(key):
			hasContent = true
			if text, ok := value.(string); ok {
				for _, match := range patchFilePattern.FindAllStringSubmatch(text, -1) {
					if path := normalizeSessionPath(match[1], cwd); path != "" {
						out = append(out, path)
					}
				}
				for _, match := range diffFilePattern.FindAllStringSubmatch(text, -1) {
					if path := normalizeSessionPath(match[1], cwd); path != "" {
						out = append(out, path)
					}
				}
			}
		}
	}
	// Read-only tools may carry a path but no content; never list those.
	if !hasContent {
		return nil
	}
	return dedupePaths(out)
}

func isShellCommandKey(key string) bool {
	switch strings.ToLower(key) {
	case "command", "cmd", "script", "input":
		return true
	default:
		return false
	}
}

func shellToolName(name string) bool {
	for _, marker := range shellTools {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func extractShellFilePaths(command, cwd string) []string {
	base := strings.TrimSpace(cwd)
	if match := shellCDPattern.FindStringSubmatch(command); len(match) > 0 {
		target := ""
		for index := 1; index < len(match); index++ {
			if strings.TrimSpace(match[index]) != "" {
				target = strings.TrimSpace(match[index])
				break
			}
		}
		if target != "" {
			target = strings.Trim(target, `"'`)
			if filepath.IsAbs(target) {
				base = filepath.Clean(target)
			} else if base != "" {
				base = filepath.Clean(filepath.Join(base, target))
			}
		}
	}
	var out []string
	for _, token := range shellPathPattern.FindAllString(command, -1) {
		token = strings.Trim(token, `"'`+"`()[]{}<>,;")
		if token == "" || strings.Contains(token, "://") || !shellFileExtension.MatchString(token) {
			continue
		}
		extension := strings.ToLower(filepath.Ext(token))
		if _, ignored := shellIgnoredExtensions[extension]; ignored {
			continue
		}
		path := token
		if !filepath.IsAbs(path) {
			if base == "" {
				continue
			}
			path = filepath.Join(base, path)
		}
		path = filepath.Clean(path)
		lower := strings.ToLower(path)
		ignored := false
		for _, segment := range shellIgnoredSegments {
			if strings.Contains(lower, segment) {
				ignored = true
				break
			}
		}
		if ignored {
			continue
		}
		normalized := normalizeSessionPath(path, base)
		if normalized == "" {
			continue
		}
		// Shell commands often reference host paths that are not part of this
		// session workspace (build machines, /etc, /tmp artifacts). Keep only
		// files beneath the session cwd for shell-derived candidates.
		if strings.TrimSpace(cwd) != "" {
			root := filepath.Clean(cwd)
			relative, err := filepath.Rel(root, normalized)
			if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue
			}
		}
		out = append(out, normalized)
	}
	return dedupePaths(out)
}

func fileToolName(name string) bool {
	for _, marker := range fileProducingTools {
		if strings.Contains(name, marker) {
			return true
		}
	}
	return false
}

func isFilePathKey(key string) bool {
	_, ok := filePathKeys[strings.ToLower(key)]
	return ok
}

func isFileContentKey(key string) bool {
	_, ok := fileContentKeys[strings.ToLower(key)]
	return ok
}

func normalizeSessionPath(raw, cwd string) string {
	value := strings.TrimSpace(raw)
	value = strings.Trim(value, "`\"'")
	if value == "" || strings.HasPrefix(value, "-") || strings.ContainsRune(value, 0) {
		return ""
	}
	if strings.Contains(value, "\n") || strings.Contains(value, "\r") {
		return ""
	}
	if !filepath.IsAbs(value) {
		if strings.TrimSpace(cwd) == "" {
			return ""
		}
		value = filepath.Join(cwd, value)
	}
	value = filepath.Clean(value)
	if !filepath.IsAbs(value) {
		return ""
	}
	base := filepath.Base(value)
	if base == "." || base == ".." || strings.ContainsAny(base, "()?*<>|{}\"'`") {
		return ""
	}
	// Ignore obvious URL/pipe pseudo-paths.
	if strings.HasPrefix(value, "/dev/") || strings.HasPrefix(value, "/proc/") || strings.HasPrefix(value, "/sys/") {
		return ""
	}
	return value
}

func dedupePaths(paths []string) []string {
	if len(paths) < 2 {
		return paths
	}
	seen := map[string]struct{}{}
	out := paths[:0]
	for _, path := range paths {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	return out
}

func (s *Server) handleSessionFiles(w http.ResponseWriter, r *http.Request, user User) {
	handleSessionFiles(s, w, r, user)
}
