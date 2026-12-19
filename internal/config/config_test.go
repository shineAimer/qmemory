package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"qmemory/internal/config"
	"qmemory/internal/ingest"
)

func TestDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("QMEMORY_HOME", "")
	t.Setenv("QMEMORY_CONFIG", "")
	if got := config.DefaultPath(); got != filepath.Join(home, ".local/share/qmemory/config.json") {
		t.Fatal(got)
	}
	t.Setenv("QMEMORY_HOME", home+"/custom/tmp/../vault/")
	if got := config.DefaultPath(); got != filepath.Join(home, "custom/config.json") {
		t.Fatal(got)
	}
	t.Setenv("QMEMORY_CONFIG", "settings.json")
	if got := config.DefaultPath(); got != "settings.json" {
		t.Fatal(got)
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("QMEMORY_CONFIG", path)
	if !reflect.DeepEqual(config.Load(), config.FileConfig{}) {
		t.Fatal("missing file returned nonzero config")
	}
	for _, tc := range []struct {
		data string
		want config.FileConfig
	}{
		{`{"llm_protocol":"openai","ignore_dirs":1}`, config.FileConfig{}},
		{`{`, config.FileConfig{}},
		{`{"llm_model":"demo","ignore_dirs":["sample"]}`, config.FileConfig{LLMModel: "demo", IgnoreDirs: []string{"sample"}}},
	} {
		clean, _ := ingest.Redact(tc.data)
		if err := os.WriteFile(path, []byte(clean), 0600); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(config.Load(), tc.want) {
			t.Fatalf("unexpected config for %s", tc.data)
		}
	}
}

func TestFileConfigJSON(t *testing.T) {
	if data, err := json.Marshal(config.FileConfig{}); err != nil || string(data) != "{}" {
		t.Fatalf("zero config=%s err=%v", data, err)
	}
	const raw = `{"llm_protocol":"openai","llm_base_url":"http://localhost","llm_api_key":"dummy","llm_model":"primary","merge_model":"secondary","ignore_dirs":["temp-*"]}`
	var cfg config.FileConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	want := config.FileConfig{LLMProtocol: "openai", LLMBaseURL: "http://localhost", LLMAPIKey: "dummy", LLMModel: "primary", MergeModel: "secondary", IgnoreDirs: []string{"temp-*"}}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatal("unexpected field mapping")
	}
}
