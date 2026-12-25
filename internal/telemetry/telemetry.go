// Package telemetry stores and summarizes local QMemory activity.
package telemetry

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"qmemory/internal/ingest"
)

const maxLogBytes = 2 << 20

// Event is one MCP or hook operation. MCP kinds are mcp_initialize,
// mcp_search, mcp_read and mcp_record. Hook events use kind hook and an action.
type Event struct {
	TS            time.Time `json:"ts"`
	Kind          string    `json:"kind"`
	Project       string    `json:"project,omitempty"`
	Client        string    `json:"client,omitempty"`
	SessionKey    string    `json:"session_key,omitempty"`
	Query         string    `json:"query,omitempty"`
	CardID        string    `json:"card_id,omitempty"`
	Action        string    `json:"action,omitempty"`
	Hits          int       `json:"hits,omitempty"`
	Hit           bool      `json:"hit,omitempty"`
	IndexBytes    int       `json:"index_bytes,omitempty"`
	Created       int       `json:"created,omitempty"`
	Refined       int       `json:"refined,omitempty"`
	Superseded    int       `json:"superseded,omitempty"`
	QuotesDropped int       `json:"quotes_dropped,omitempty"`
	DurationMS    int64     `json:"duration_ms,omitempty"`
	Error         string    `json:"error,omitempty"`
}

func LogPath(vaultRoot string) string {
	if strings.TrimSpace(vaultRoot) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(vaultRoot), "events.jsonl")
}

func cleanText(value string, limit int) string {
	value, _ = ingest.Redact(value)
	value = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\u0085", " ", "\u2028", " ", "\u2029", " ").Replace(value)
	value = strings.TrimSpace(value)
	for i := range value {
		if limit == 0 {
			return value[:i]
		}
		limit--
	}
	return value
}

// NormalizeClient cleans a client name and resolves known aliases.
func NormalizeClient(name string) string {
	name = strings.ToLower(strings.TrimSpace(cleanText(name, 40)))
	switch name {
	case "antigravity-client":
		return "antigravity"
	case "claude":
		return "claude-code"
	case "codex-mcp-client":
		return "codex"
	default:
		return name
	}
}

// InferClient returns the client name, falling back to the session key prefix.
func InferClient(ev Event) string {
	if client := NormalizeClient(ev.Client); client != "" {
		return client
	}
	if prefix, _, ok := strings.Cut(ev.SessionKey, ":"); ok {
		if client := NormalizeClient(prefix); client != "" {
			return client
		}
	}
	return "unknown"
}

func lockTelemetry(path string, lockType int) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(path), ".events.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = syscall.Flock(int(lock.Fd()), lockType|syscall.LOCK_NB)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = lock.Close()
			return nil, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = lock.Close()
			return nil, fmt.Errorf("telemetry lock timed out: %w", err)
		}
		time.Sleep(min(remaining, 20*time.Millisecond))
	}
}

// Append writes one event under the rotation lock.
func Append(vaultRoot string, ev Event) error {
	path := LogPath(vaultRoot)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if ev.TS.IsZero() {
		ev.TS = time.Now().UTC()
	}
	ev.Client = NormalizeClient(ev.Client)
	ev.Kind = cleanText(ev.Kind, 40)
	ev.Project = cleanText(ev.Project, 80)
	ev.SessionKey = cleanText(ev.SessionKey, 120)
	ev.CardID = cleanText(ev.CardID, 80)
	ev.Action = cleanText(ev.Action, 40)
	ev.Query = cleanText(ev.Query, 120)
	ev.Error = cleanText(ev.Error, 200)
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	lock, err := lockTelemetry(path, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()

	info, err := os.Stat(path)
	switch {
	case err == nil:
		if info.Size() > 0 && info.Size()+int64(len(line)) > maxLogBytes {
			if err := os.Rename(path, path+".1"); err != nil {
				return err
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Chmod(0600); err != nil {
		return err
	}
	_, err = file.Write(line)
	return err
}

// ReadWindow returns valid events in file order, oldest file first.
func ReadWindow(vaultRoot string, since time.Time) ([]Event, error) {
	var events []Event
	path := LogPath(vaultRoot)
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if lock, err := lockTelemetry(path, syscall.LOCK_SH); err == nil {
		defer lock.Close()
	}
	for _, name := range []string{path + ".1", path} {
		file, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		reader := bufio.NewReader(file)
		for {
			line, err := reader.ReadBytes('\n')
			var ev Event
			if json.Unmarshal(line, &ev) == nil && !ev.TS.IsZero() && ev.Kind != "" && !ev.TS.Before(since) {
				events = append(events, ev)
			}
			if err != nil {
				file.Close()
				if !errors.Is(err, io.EOF) {
					return nil, err
				}
				break
			}
		}
	}
	return events, nil
}

type MCPStats struct {
	Handshakes    int     `json:"handshakes"`
	HandshakeHits int     `json:"handshake_hits"`
	HandshakeRate float64 `json:"handshake_rate"`
	Searches      int     `json:"searches"`
	Hits          int     `json:"hits"`
	HitRate       float64 `json:"hit_rate"`
	Reads         int     `json:"reads"`
	ReadHits      int     `json:"read_hits"`
	ReadRate      float64 `json:"read_rate"`
	Writes        int     `json:"writes"`
	AvgMS         float64 `json:"avg_ms"`
	durationMS    int64
}

type HookStats struct {
	Created       int     `json:"created"`
	Refined       int     `json:"refined"`
	Superseded    int     `json:"superseded"`
	Debounced     int     `json:"debounced"`
	Skipped       int     `json:"skipped"`
	Errors        int     `json:"errors"`
	QuotesDropped int     `json:"quotes_dropped"`
	AvgMS         float64 `json:"avg_ms"`
	events        int
	durationMS    int64
}

type RecallStats struct {
	Prompts       int     `json:"prompts"`
	Hits          int     `json:"hits"`
	HitRate       float64 `json:"hit_rate"`
	InjectedBytes int     `json:"injected_bytes"`
	AvgMS         float64 `json:"avg_ms"`
	durationMS    int64
}

type ProjectStats struct {
	MCP    MCPStats    `json:"mcp"`
	Hook   HookStats   `json:"hook"`
	Recall RecallStats `json:"recall,omitempty"`
}

type Count struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type Summary struct {
	Days              int                     `json:"days"`
	MCP               MCPStats                `json:"mcp"`
	Hook              HookStats               `json:"hook"`
	Recall            RecallStats             `json:"recall,omitempty"`
	ByProject         map[string]ProjectStats `json:"by_project"`
	ByClient          map[string]ProjectStats `json:"by_client,omitempty"`
	TopReadCards      []Count                 `json:"top_read_cards"`
	TopZeroHitQueries []Count                 `json:"top_zero_hit_queries"`
	RecentErrors      []Event                 `json:"recent_errors"`
}

func eventKind(ev Event) string {
	if ev.Kind == "mcp" {
		return "mcp_" + ev.Action
	}
	return ev.Kind
}

func (stats *ProjectStats) add(ev Event) {
	mcp, hook := &stats.MCP, &stats.Hook
	switch eventKind(ev) {
	case "mcp_initialize", "mcp_handshake", "mcp_init":
		mcp.Handshakes++
		if ev.Hit || ev.IndexBytes > 0 {
			mcp.HandshakeHits++
		}
	case "mcp_search":
		mcp.Searches++
		if ev.Hit || ev.Hits > 0 {
			mcp.Hits++
		}
	case "mcp_read":
		mcp.Reads++
		if ev.Error == "" {
			mcp.ReadHits++
		}
	case "mcp_record", "mcp_write":
		mcp.Writes++
	case "recall":
		stats.Recall.Prompts++
		if ev.Hit || ev.Hits > 0 {
			stats.Recall.Hits++
			stats.Recall.InjectedBytes += ev.IndexBytes
		}
		stats.Recall.durationMS += ev.DurationMS
		return
	case "hook":
		hook.Created += ev.Created
		hook.Refined += ev.Refined
		hook.Superseded += ev.Superseded
		hook.QuotesDropped += ev.QuotesDropped
		switch ev.Action {
		case "debounce", "debounced":
			hook.Debounced++
			return
		case "queued":
			return
		case "skip", "skipped":
			hook.Skipped++
		}
		hook.events++
		hook.durationMS += ev.DurationMS
		if ev.Error != "" || ev.Action == "error" {
			hook.Errors++
		}
		return
	default:
		return
	}
	mcp.durationMS += ev.DurationMS
}

func (stats *ProjectStats) finish() {
	mcp, hook := &stats.MCP, &stats.Hook
	if mcp.Handshakes > 0 {
		mcp.HandshakeRate = float64(mcp.HandshakeHits) / float64(mcp.Handshakes)
	}
	if mcp.Searches > 0 {
		mcp.HitRate = float64(mcp.Hits) / float64(mcp.Searches)
	}
	if mcp.Reads > 0 {
		mcp.ReadRate = float64(mcp.ReadHits) / float64(mcp.Reads)
	}
	if n := mcp.Handshakes + mcp.Searches + mcp.Reads + mcp.Writes; n > 0 {
		mcp.AvgMS = float64(mcp.durationMS) / float64(n)
	}
	if hook.events > 0 {
		hook.AvgMS = float64(hook.durationMS) / float64(hook.events)
	}
	if stats.Recall.Prompts > 0 {
		stats.Recall.HitRate = float64(stats.Recall.Hits) / float64(stats.Recall.Prompts)
		stats.Recall.AvgMS = float64(stats.Recall.durationMS) / float64(stats.Recall.Prompts)
	}
}

func topCounts(counts map[string]int) []Count {
	items := make([]Count, 0, len(counts))
	for value, count := range counts {
		items = append(items, Count{Value: value, Count: count})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Count != items[j].Count {
			return items[i].Count > items[j].Count
		}
		return items[i].Value < items[j].Value
	})
	return items[:min(len(items), 10)]
}

// Summarize aggregates the supplied window and records its requested length in days.
func Summarize(events []Event, days int) Summary {
	result := Summary{Days: days, ByProject: make(map[string]ProjectStats), ByClient: make(map[string]ProjectStats), RecentErrors: []Event{}}
	var total ProjectStats
	cards := make(map[string]int)
	queries := make(map[string]int)
	for _, ev := range events {
		total.add(ev)
		name := InferClient(ev)
		client := result.ByClient[name]
		client.add(ev)
		result.ByClient[name] = client
		if ev.Project != "" {
			project := result.ByProject[ev.Project]
			project.add(ev)
			result.ByProject[ev.Project] = project
		}
		switch eventKind(ev) {
		case "mcp_read":
			if ev.CardID != "" && ev.Error == "" {
				cards[ev.CardID]++
			}
		case "mcp_search":
			if ev.Query != "" && !ev.Hit && ev.Hits == 0 && ev.Error == "" {
				queries[ev.Query]++
			}
		}
		if ev.Error != "" {
			result.RecentErrors = append(result.RecentErrors, ev)
		}
	}
	total.finish()
	result.MCP, result.Hook, result.Recall = total.MCP, total.Hook, total.Recall
	for name, project := range result.ByProject {
		project.finish()
		result.ByProject[name] = project
	}
	for name, client := range result.ByClient {
		client.finish()
		result.ByClient[name] = client
	}
	result.TopReadCards = topCounts(cards)
	result.TopZeroHitQueries = topCounts(queries)
	sort.SliceStable(result.RecentErrors, func(i, j int) bool {
		return result.RecentErrors[i].TS.After(result.RecentErrors[j].TS)
	})
	result.RecentErrors = result.RecentErrors[:min(len(result.RecentErrors), 10)]
	return result
}
