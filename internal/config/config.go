// Package config reads optional user settings shared by ingestion and extraction.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type FileConfig struct {
	LLMProtocol string   `json:"llm_protocol,omitempty"`
	LLMBaseURL  string   `json:"llm_base_url,omitempty"`
	LLMAPIKey   string   `json:"llm_api_key,omitempty"`
	LLMModel    string   `json:"llm_model,omitempty"`
	MergeModel  string   `json:"merge_model,omitempty"`
	IgnoreDirs  []string `json:"ignore_dirs,omitempty"`
}

// DefaultPath resolves the config file next to the vault.
func DefaultPath() string {
	if path := strings.TrimSpace(os.Getenv("QMEMORY_CONFIG")); path != "" {
		return path
	}
	if root := strings.TrimSpace(os.Getenv("QMEMORY_HOME")); root != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(root)), "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "qmemory", "config.json")
}

// Load ignores missing, unreadable or invalid files, including partial decodes.
func Load() FileConfig {
	var cfg FileConfig
	data, err := os.ReadFile(DefaultPath())
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return FileConfig{}
	}
	return cfg
}
