package ingest

import (
	"path"
	"strings"
)

// ResolveProject normalizes a session directory and identifies its project.
func ResolveProject(cwd string) (slug string, canonicalRoot string, skip bool) {
	root := strings.ReplaceAll(strings.TrimSpace(cwd), "\\", "/")
	lower := strings.ToLower(root)
	for _, prefix := range []string{"//?/unc/wsl$/", "//?/unc/wsl.localhost/", "//wsl$/", "//wsl.localhost/"} {
		if strings.HasPrefix(lower, prefix) {
			_, rest, found := strings.Cut(root[len(prefix):], "/")
			if !found {
				return "", "", true
			}
			root = "/" + rest
			break
		}
	}
	if root == "" {
		return "", "", true
	}
	root = path.Clean(root)
	lower = strings.ToLower(root)
	for _, component := range strings.Split(lower, "/") {
		if component == "shrimp-pilot" || strings.HasPrefix(component, "venue-eval-") ||
			component == "t3-rd-check" || component == "t3-upgrade-workflow-check" || component == "t3-team" {
			return "", root, true
		}
	}
	if lower == "/tmp" || strings.HasPrefix(lower, "/tmp/") {
		return "", root, true
	}
	// Bare user home directories (/home/<user>, /mnt/c/users/<user>, c:/users/<user>) map to personal
	if strings.Count(strings.Trim(lower, "/"), "/") == 1 && strings.HasPrefix(lower, "/home/") {
		return "personal", root, false
	}
	if parts := strings.Split(strings.Trim(lower, "/"), "/"); (len(parts) == 3 && parts[0] == "c:" && parts[1] == "users") ||
		(len(parts) == 4 && parts[0] == "mnt" && parts[1] == "c" && parts[2] == "users") {
		return "personal", root, false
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
