package ingest

import (
	"os"
	"path"
	"strings"

	"qmemory/internal/config"
)

func cleanWithinRoot(rel string) (string, bool) {
	depth := 0
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			if depth == 0 {
				return "", false
			}
			depth--
		default:
			depth++
		}
	}
	return path.Clean("/" + rel), true
}

// TranslateHostPath normalizes Windows drive and WSL UNC paths for Linux.
func TranslateHostPath(raw string) string {
	root := strings.TrimSpace(raw)
	if root == "" {
		return ""
	}
	windows := strings.ReplaceAll(root, "\\", "/")
	lower := strings.ToLower(windows)
	for _, prefix := range []string{"//?/unc/wsl$/", "//?/unc/wsl.localhost/", "//wsl$/", "//wsl.localhost/"} {
		if strings.HasPrefix(lower, prefix) {
			distro, rest, found := strings.Cut(windows[len(prefix):], "/")
			if !found || distro == "" || distro == "." || distro == ".." || strings.ContainsRune(distro, ':') {
				return ""
			}
			cleaned, ok := cleanWithinRoot(rest)
			if !ok {
				return ""
			}
			return cleaned
		}
	}
	if strings.HasPrefix(lower, "//?/") && len(lower) >= 6 && lower[4] >= 'a' && lower[4] <= 'z' && (len(lower) == 6 && lower[5] == ':' || strings.HasPrefix(lower[5:], ":/")) {
		windows = windows[4:]
		lower = lower[4:]
	}
	if len(lower) >= 2 && lower[0] >= 'a' && lower[0] <= 'z' && (len(lower) == 2 && lower[1] == ':' || strings.HasPrefix(lower[1:], ":/")) {
		cleaned, ok := cleanWithinRoot(windows[2:])
		if !ok {
			return ""
		}
		return path.Clean("/mnt/" + lower[:1] + cleaned)
	}
	return path.Clean(root)
}

// ResolveProject normalizes a session directory and identifies its project.
func ResolveProject(cwd string) (slug string, canonicalRoot string, skip bool) {
	root := TranslateHostPath(cwd)
	if root == "" || root == "/" {
		return "", root, true
	}
	lower := strings.ToLower(root)
	patterns := append(config.Load().IgnoreDirs, strings.Split(os.Getenv("QMEMORY_IGNORE_DIRS"), ",")...)
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == "" {
			continue
		}
		name, prefix := strings.CutSuffix(pattern, "*")
		for component := range strings.SplitSeq(lower, "/") {
			if component != "" && (component == name || prefix && strings.HasPrefix(component, name)) {
				return "", root, true
			}
		}
	}
	if lower == "/mnt/c/windows" ||
		strings.HasPrefix(lower, "/mnt/c/windows/") ||
		strings.Contains(lower+"/", "/appdata/local/programs/") ||
		strings.Contains(lower+"/", "/program files/") ||
		strings.Contains(lower+"/", "/program files (x86)/") ||
		strings.Contains(lower+"/", "/windowsapps/") {
		return "personal", root, false
	}
	if lower == "/tmp" || strings.HasPrefix(lower, "/tmp/") {
		return "", root, true
	}
	// Bare user home directories (/home/<user>, /mnt/c/users/<user>) map to personal
	if strings.Count(strings.Trim(lower, "/"), "/") == 1 && strings.HasPrefix(lower, "/home/") {
		return "personal", root, false
	}
	if parts := strings.Split(strings.Trim(lower, "/"), "/"); parts[0] == "mnt" && len(parts) >= 2 && len(parts[1]) == 1 {
		if len(parts) == 2 || (len(parts) == 4 && parts[2] == "users") {
			return "personal", root, false
		}
	}
	for _, personal := range []string{"/documents/codex", "/.t3/scratch"} {
		if index := strings.Index(lower+"/", personal+"/"); index >= 0 {
			return "personal", root[:index+len(personal)], false
		}
	}
	if index := strings.Index(lower, "/.t3/worktrees/"); index >= 0 {
		after := root[index+len("/.t3/worktrees/"):]
		proj, _, _ := strings.Cut(after, "/")
		if proj != "" {
			return strings.ToLower(proj), root[:index+len("/.t3/worktrees/")+len(proj)], false
		}
	}
	if index := strings.Index(root, "/.worktrees/"); index >= 0 {
		root = root[:index]
	}
	return strings.ToLower(path.Base(root)), root, false
}

// IsScratchPath reports whether cwd points to a temporary T3 scratch workspace
// (e.g. ~/.t3/scratch/...), which should remain readable in MCP personal scope
// while skipping background Stop-hook auto-extraction.
func IsScratchPath(cwd string) bool {
	root := TranslateHostPath(cwd)
	if root == "" {
		return false
	}
	lower := strings.ToLower(root)
	return strings.Contains(lower+"/", "/.t3/scratch/")
}
