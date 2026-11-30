package chat

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	agent "github.com/saanuregh/agent-cli-connector"
)

type cachedPiSession struct {
	size    int64
	modNano int64
	summary agent.SessionSummary
	valid   bool
}

var (
	piSessionMu    sync.RWMutex
	piSessionCache = map[string]cachedPiSession{}
)

func piSessionsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent", "sessions")
}

func invalidatePiSessionCache(path string) {
	piSessionMu.Lock()
	if path == "" {
		piSessionCache = map[string]cachedPiSession{}
	} else {
		delete(piSessionCache, path)
	}
	piSessionMu.Unlock()
}

// fastListPiSessions scans ~/.pi/agent/sessions/**/*.jsonl in parallel,
// reading only head/tail chunks (<= 256 KB per file) and caching parsed
// summaries by (path, size, modTime) so /resume opens in milliseconds even
// with hundreds of MB of session logs.
func fastListPiSessions(limit int) []agent.SessionSummary {
	root := piSessionsDir()
	if root == "" {
		return nil
	}
	type fileEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	var files []fileEntry
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() == 0 {
			return nil
		}
		files = append(files, fileEntry{path: p, size: info.Size(), modTime: info.ModTime()})
		return nil
	})
	if len(files) == 0 {
		return nil
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})
	if limit > 0 && len(files) > limit {
		files = files[:limit]
	}

	results := make([]agent.SessionSummary, len(files))
	valid := make([]bool, len(files))

	var uncached []int
	piSessionMu.RLock()
	for i, fe := range files {
		if c, ok := piSessionCache[fe.path]; ok && c.size == fe.size && c.modNano == fe.modTime.UnixNano() {
			results[i] = c.summary
			valid[i] = c.valid
		} else {
			uncached = append(uncached, i)
		}
	}
	piSessionMu.RUnlock()

	if len(uncached) > 0 {
		workers := min(len(uncached), max(2, runtime.NumCPU()))
		jobs := make(chan int, len(uncached))
		for _, idx := range uncached {
			jobs <- idx
		}
		close(jobs)

		type parsed struct {
			idx   int
			sum   agent.SessionSummary
			valid bool
		}
		outCh := make(chan parsed, len(uncached))
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					fe := files[idx]
					sum, ok := parsePiSessionFast(fe.path, fe.size, fe.modTime)
					outCh <- parsed{idx: idx, sum: sum, valid: ok}
				}
			}()
		}
		wg.Wait()
		close(outCh)

		piSessionMu.Lock()
		for p := range outCh {
			fe := files[p.idx]
			results[p.idx] = p.sum
			valid[p.idx] = p.valid
			piSessionCache[fe.path] = cachedPiSession{
				size:    fe.size,
				modNano: fe.modTime.UnixNano(),
				summary: p.sum,
				valid:   p.valid,
			}
		}
		piSessionMu.Unlock()
	}

	out := make([]agent.SessionSummary, 0, len(files))
	for i := range files {
		if valid[i] {
			out = append(out, results[i])
		}
	}
	return out
}

const piFastChunkBytes = 128 * 1024

func parsePiSessionFast(path string, size int64, modTime time.Time) (agent.SessionSummary, bool) {
	f, err := os.Open(path)
	if err != nil {
		return agent.SessionSummary{}, false
	}
	defer f.Close()

	headLen := min(size, int64(piFastChunkBytes))
	headBuf := make([]byte, headLen)
	n, _ := io.ReadFull(f, headBuf)
	headBuf = headBuf[:n]

	var tailBuf []byte
	if size > int64(piFastChunkBytes) {
		start := max(int64(piFastChunkBytes), size-int64(piFastChunkBytes))
		if _, err := f.Seek(start, io.SeekStart); err == nil {
			tailBuf = make([]byte, size-start)
			m, _ := io.ReadFull(f, tailBuf)
			tailBuf = tailBuf[:m]
			// Drop the partial first line in the tail chunk.
			if nl := bytes.IndexByte(tailBuf, '\n'); nl >= 0 {
				tailBuf = tailBuf[nl+1:]
			}
		}
	}

	sum := agent.SessionSummary{UpdatedAt: modTime}
	parseChunk := func(buf []byte, isTail bool) {
		scanner := bufio.NewScanner(bytes.NewReader(buf))
		scanner.Buffer(make([]byte, 0, 64*1024), 256*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) < 2 || line[0] != '{' {
				continue
			}
			switch {
			case bytes.Contains(line, []byte(`"type":"session"`)):
				var rec struct {
					Type      string `json:"type"`
					ID        string `json:"id"`
					Cwd       string `json:"cwd"`
					Timestamp string `json:"timestamp"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Type == "session" {
					if rec.ID != "" {
						sum.ID = rec.ID
					}
					if rec.Cwd != "" {
						sum.Cwd = rec.Cwd
					}
				}
			case bytes.Contains(line, []byte(`"type":"session_info"`)):
				var rec struct {
					Type string `json:"type"`
					Name string `json:"name"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Type == "session_info" && strings.TrimSpace(rec.Name) != "" {
					sum.Title = strings.TrimSpace(rec.Name)
				}
			case bytes.Contains(line, []byte(`"type":"model_change"`)):
				var rec struct {
					Type     string `json:"type"`
					Provider string `json:"provider"`
					ModelID  string `json:"modelId"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Type == "model_change" && rec.ModelID != "" {
					if rec.Provider != "" {
						sum.Model = rec.Provider + "/" + rec.ModelID
					} else {
						sum.Model = rec.ModelID
					}
				}
			case bytes.Contains(line, []byte(`"role":"user"`)):
				// Skip giant base64 image lines when extracting prompt preview
				if len(line) > 128*1024 {
					continue
				}
				var rec struct {
					Type    string `json:"type"`
					Message struct {
						Role    string          `json:"role"`
						Content json.RawMessage `json:"content"`
					} `json:"message"`
				}
				if json.Unmarshal(line, &rec) == nil && rec.Message.Role == "user" {
					if txt := extractPiUserText(rec.Message.Content); txt != "" {
						if !isTail && sum.FirstPrompt == "" {
							sum.FirstPrompt = txt
						}
						sum.LastPrompt = txt
					}
				}
			}
		}
	}

	parseChunk(headBuf, false)
	if len(tailBuf) > 0 {
		parseChunk(tailBuf, true)
	}
	if sum.ID == "" {
		// Fallback: extract UUID from filename <timestamp>_<uuid>.jsonl
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if idx := strings.LastIndexByte(base, '_'); idx >= 0 && idx+1 < len(base) {
			sum.ID = base[idx+1:]
		}
	}
	if sum.ID == "" {
		return agent.SessionSummary{}, false
	}
	return sum, true
}

func extractPiUserText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		for _, p := range parts {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				return strings.TrimSpace(p.Text)
			}
		}
	}
	return ""
}

func findPiSessionFile(sessionID string) string {
	root := piSessionsDir()
	if root == "" || sessionID == "" {
		return ""
	}
	suffix := "_" + strings.ToLower(sessionID) + ".jsonl"
	var found string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		lower := strings.ToLower(d.Name())
		if strings.HasSuffix(lower, suffix) || lower == strings.ToLower(sessionID)+".jsonl" {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func renamePiSession(sessionID, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("empty session title")
	}
	path := findPiSessionFile(sessionID)
	if path == "" {
		return fmt.Errorf("pi session %s not found", sessionID)
	}
	var idBytes [4]byte
	_, _ = rand.Read(idBytes[:])
	rec := map[string]any{
		"type":      "session_info",
		"id":        hex.EncodeToString(idBytes[:]),
		"parentId":  nil,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"name":      title,
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	invalidatePiSessionCache(path)
	return nil
}
