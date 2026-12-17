package main

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/mattn/go-isatty"
	"hash/crc64"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	gameTag                 = "Arknights_EN"
	apiBase                 = "https://api-launcher-en.yo-star.com"
	siteAPI                 = "https://www.arknights.global/api/resource/game-download-link?index=1&size=999"
	fallbackLauncherVersion = "1.8.1"
	authSalt                = "DE7108E9B2842FD460F4777702727869"
	maxAttempts             = 6
)

var (
	crcTable          = crc64.MakeTable(crc64.ECMA)
	launcherVersionRE = regexp.MustCompile(`Gamelauncher-([0-9]+(?:\.[0-9]+)+)-setup\.exe`)
)

type sizeValue string

func (s *sizeValue) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if len(raw) >= 2 && raw[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		raw = v
	}
	*s = sizeValue(raw)
	return nil
}

func (s sizeValue) Int64() (int64, error) {
	n, err := strconv.ParseInt(string(s), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", string(s), err)
	}
	if n < 0 {
		return 0, fmt.Errorf("invalid size %q", string(s))
	}
	return n, nil
}

type fileEntry struct {
	Path string    `json:"path"`
	Hash string    `json:"hash"`
	Size sizeValue `json:"size"`
}

func (f fileEntry) want() (int64, uint64, error) {
	size, err := f.Size.Int64()
	if err != nil {
		return 0, 0, fmt.Errorf("%s: %w", f.Path, err)
	}
	hash, err := strconv.ParseUint(f.Hash, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%s: invalid hash %q", f.Path, f.Hash)
	}
	return size, hash, nil
}

type gameConfig struct {
	LatestVersion  string `json:"game_latest_version"`
	LatestFilePath string `json:"game_latest_file_path"`
}

type cdnConfig struct {
	Primary string `json:"primary_cdn"`
	Backup  string `json:"back_up_cdn"`
}

type manifestURLData struct {
	URL string `json:"url"`
}

type manifest struct {
	Source string      `json:"source"`
	File   []fileEntry `json:"file"`
}

type release struct {
	version  string
	basis    string
	source   string
	files    []fileEntry
	baseURLs []string
}

func releaseSize(rel *release) (int64, error) {
	var total int64
	for _, f := range rel.files {
		size, _, err := f.want()
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// The manifest lists every file twice (once as "//path", once as "/path").
func dedupeFiles(entries []fileEntry) ([]fileEntry, error) {
	files := make([]fileEntry, 0, len(entries))
	seen := make(map[string]fileEntry, len(entries))
	for _, f := range entries {
		if _, _, err := f.want(); err != nil {
			return nil, err
		}
		key, err := relPath(f.Path)
		if err != nil {
			return nil, err
		}
		if prev, ok := seen[key]; ok {
			if prev.Hash != f.Hash || prev.Size != f.Size {
				return nil, fmt.Errorf("conflicting manifest entries for %q", f.Path)
			}
			continue
		}
		seen[key] = f
		files = append(files, f)
	}
	return files, nil
}

func authHeader(launcherVersion string) string {
	head := struct {
		GameTag string `json:"game_tag"`
		Time    int64  `json:"time"`
		Version string `json:"version"`
	}{gameTag, time.Now().Unix(), launcherVersion}
	headJSON, _ := json.Marshal(head)
	sum := md5.Sum([]byte(string(headJSON) + authSalt))
	body, _ := json.Marshal(struct {
		Head json.RawMessage `json:"head"`
		Sign string          `json:"sign"`
	}{headJSON, fmt.Sprintf("%x", sum)})
	return string(body)
}

type apiClient struct {
	hc              *http.Client
	launcherVersion string
}

func (a apiClient) get(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authHeader(a.launcherVersion))
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")
	req.Header.Set("User-Agent", "arknights-dl/1.0")
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s: %s", resp.Status, snippet(body))
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if env.Code != 200 {
		return fmt.Errorf("code %d: %s", env.Code, env.Msg)
	}
	return json.Unmarshal(env.Data, out)
}

func getJSON(ctx context.Context, hc *http.Client, rawURL string, out any, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "arknights-dl/1.0")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s: %s", resp.Status, snippet(body))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return err
	}
	return nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func latestLauncherVersion(ctx context.Context, hc *http.Client) string {
	var res struct {
		Data struct {
			Rows []struct {
				Client string `json:"client"`
			} `json:"rows"`
		} `json:"data"`
	}
	if err := getJSON(ctx, hc, siteAPI, &res, 1<<20); err != nil {
		return fallbackLauncherVersion
	}
	for _, row := range res.Data.Rows {
		if m := launcherVersionRE.FindStringSubmatch(row.Client); len(m) == 2 {
			return m[1]
		}
	}
	return fallbackLauncherVersion
}

func resolve(ctx context.Context, hc *http.Client) (*release, error) {
	a := apiClient{hc: hc, launcherVersion: latestLauncherVersion(ctx, hc)}
	var cfg gameConfig
	if err := a.get(ctx, "/api/launcher/game/config", &cfg); err != nil {
		return nil, fmt.Errorf("game config: %w", err)
	}
	if cfg.LatestVersion == "" || cfg.LatestFilePath == "" {
		return nil, errors.New("game config is missing version or manifest path")
	}
	var cdn cdnConfig
	if err := a.get(ctx, "/api/launcher/advanced/game/download/cdn", &cdn); err != nil {
		return nil, fmt.Errorf("CDN config: %w", err)
	}
	var bases []string
	for _, b := range []string{cdn.Primary, cdn.Backup} {
		if b != "" {
			bases = append(bases, strings.TrimRight(b, "/"))
		}
	}
	if len(bases) == 0 {
		return nil, errors.New("CDN config returned no download hosts")
	}
	endpoint := "/api/launcher/game/config/json?version=" + url.QueryEscape(cfg.LatestVersion) + "&file_path=" + url.QueryEscape(cfg.LatestFilePath)
	var mu manifestURLData
	if err := a.get(ctx, endpoint, &mu); err != nil {
		return nil, fmt.Errorf("manifest URL: %w", err)
	}
	if mu.URL == "" {
		return nil, errors.New("manifest URL is empty")
	}
	var man manifest
	if err := getJSON(ctx, hc, mu.URL, &man, 128<<20); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if len(man.File) == 0 {
		return nil, errors.New("manifest contains no files")
	}
	return &release{
		version:  cfg.LatestVersion,
		basis:    cfg.LatestFilePath,
		source:   man.Source,
		files:    man.File,
		baseURLs: bases,
	}, nil
}

func fileURL(base, source, name string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid CDN URL %q", base)
	}
	var segs []string
	for _, part := range []string{source, name} {
		for _, seg := range strings.Split(part, "/") {
			if seg != "" {
				segs = append(segs, url.PathEscape(seg))
			}
		}
	}
	if len(segs) == 0 {
		return "", errors.New("empty download path")
	}
	return u.Scheme + "://" + u.Host + "/" + strings.Join(segs, "/"), nil
}

func relPath(p string) (string, error) {
	if strings.ContainsRune(p, '\x00') || strings.Contains(p, `\`) {
		return "", fmt.Errorf("unsafe path %q", p)
	}
	var parts []string
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("unsafe path %q", p)
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("empty path %q", p)
	}
	rel := filepath.FromSlash(strings.Join(parts, "/"))
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("unsafe path %q", p)
	}
	return rel, nil
}

func localPath(root, rel string) (string, error) {
	r, err := relPath(rel)
	if err != nil {
		return "", err
	}
	full := filepath.Join(root, r)
	inner, err := filepath.Rel(root, full)
	if err != nil || inner == ".." || strings.HasPrefix(inner, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes destination: %q", rel)
	}
	return full, nil
}

func crc64File(name string) (uint64, error) {
	f, err := os.Open(name)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := crc64.New(crcTable)
	if _, err := io.Copy(h, f); err != nil {
		return 0, err
	}
	return h.Sum64(), nil
}

func fileMatches(name string, size int64, want uint64) bool {
	st, err := os.Stat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return false
	}
	if size == 0 {
		return want == 0
	}
	got, err := crc64File(name)
	return err == nil && got == want
}

type countWriter struct {
	f       *os.File
	counter *atomic.Int64
}

func (w countWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if n > 0 {
		w.counter.Add(int64(n))
	}
	return n, err
}

func fetchInto(ctx context.Context, hc *http.Client, rawURL, part string, start, expected int64, counter *atomic.Int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "arknights-dl/1.0")
	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	flags := os.O_CREATE | os.O_WRONLY
	switch resp.StatusCode {
	case http.StatusOK:
		// Server ignored Range; write the response from the beginning.
		flags |= os.O_TRUNC
		counter.Store(0)
	case http.StatusPartialContent:
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		if start == expected {
			return nil
		}
		os.Remove(part)
		counter.Store(0)
		return fmt.Errorf("HTTP 416 for range starting at %d", start)
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %s: %s", resp.Status, snippet(body))
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(countWriter{f: f, counter: counter}, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func replaceFile(part, full string) error {
	err := os.Rename(part, full)
	if err == nil {
		return nil
	}
	if st, statErr := os.Lstat(full); statErr == nil && st.IsDir() {
		if rmErr := os.Remove(full); rmErr != nil {
			return rmErr
		}
		return os.Rename(part, full)
	}
	return err
}

const (
	stateUnchanged = iota
	stateReplaced
	stateNew
)

type plannedFile struct {
	index int
	size  int64
	start int64
}

type downloadPlan struct {
	pending   []plannedFile
	unchanged int
	replaced  int
	added     int
	bytes     int64
}

func inspectFile(root string, e fileEntry) (state int, size, start int64, err error) {
	size, wantHash, err := e.want()
	if err != nil {
		return 0, 0, 0, err
	}
	full, err := localPath(root, e.Path)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%s: %w", e.Path, err)
	}
	_, statErr := os.Lstat(full)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return 0, 0, 0, fmt.Errorf("%s: %w", e.Path, statErr)
	}
	if exists && fileMatches(full, size, wantHash) {
		return stateUnchanged, size, 0, nil
	}
	state = stateNew
	if exists {
		state = stateReplaced
	}
	if size > 0 {
		if st, err := os.Stat(full + ".part"); err == nil && st.Mode().IsRegular() && st.Size() <= size {
			start = st.Size()
		}
	}
	return state, size, start, nil
}

func planDownloads(ctx context.Context, root string, files []fileEntry, jobs int) (downloadPlan, error) {
	states := make([]int, len(files))
	sizes := make([]int64, len(files))
	starts := make([]int64, len(files))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan int, len(files))
	for i := range files {
		work <- i
	}
	close(work)

	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				if ctx.Err() != nil {
					return
				}
				state, size, start, err := inspectFile(root, files[i])
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					cancel()
					return
				}
				states[i], sizes[i], starts[i] = state, size, start
			}
		}()
	}
	wg.Wait()

	select {
	case err := <-errCh:
		return downloadPlan{}, err
	default:
	}
	if err := ctx.Err(); err != nil {
		return downloadPlan{}, err
	}

	var plan downloadPlan
	for i, state := range states {
		switch state {
		case stateUnchanged:
			plan.unchanged++
		case stateReplaced, stateNew:
			if state == stateReplaced {
				plan.replaced++
			} else {
				plan.added++
			}
			plan.pending = append(plan.pending, plannedFile{index: i, size: sizes[i], start: starts[i]})
			plan.bytes += sizes[i]
		}
	}
	return plan, nil
}

func downloadOne(ctx context.Context, hc *http.Client, root string, e fileEntry, source string, bases []string, counter *atomic.Int64) error {
	size, wantHash, err := e.want()
	if err != nil {
		return err
	}
	full, err := localPath(root, e.Path)
	if err != nil {
		return fmt.Errorf("%s: %w", e.Path, err)
	}
	if fileMatches(full, size, wantHash) {
		counter.Store(size)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("%s: %w", e.Path, err)
	}
	part := full + ".part"
	if size == 0 {
		if wantHash != 0 {
			return fmt.Errorf("%s: empty file has non-zero hash", e.Path)
		}
		if err := os.WriteFile(part, nil, 0o644); err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		if err := replaceFile(part, full); err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		counter.Store(0)
		return nil
	}
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 1 {
			delay := time.Duration(attempt-1) * time.Second
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		start := int64(0)
		if st, err := os.Stat(part); err == nil {
			if !st.Mode().IsRegular() || st.Size() > size {
				os.Remove(part)
			} else {
				start = st.Size()
			}
		}
		counter.Store(start)
		if start == size {
			if fileMatches(part, size, wantHash) {
				if err := replaceFile(part, full); err != nil {
					return fmt.Errorf("%s: %w", e.Path, err)
				}
				counter.Store(size)
				return nil
			}
			os.Remove(part)
			counter.Store(0)
			lastErr = errors.New("partial file failed checksum")
			continue
		}
		rawURL, err := fileURL(bases[(attempt-1)%len(bases)], source, e.Path)
		if err != nil {
			return err
		}
		if err := fetchInto(ctx, hc, rawURL, part, start, size, counter); err != nil {
			lastErr = err
			continue
		}
		if fileMatches(part, size, wantHash) {
			if err := replaceFile(part, full); err != nil {
				return fmt.Errorf("%s: %w", e.Path, err)
			}
			counter.Store(size)
			return nil
		}
		lastErr = errors.New("size/CRC64 mismatch after download")
		os.Remove(part)
		counter.Store(0)
	}
	return fmt.Errorf("%s: %w", strings.TrimLeft(e.Path, "/"), lastErr)
}

const (
	maxActiveRows = 10
	maxPathRunes  = 44
)

type progress struct {
	perFile    []atomic.Int64
	done       atomic.Int64
	totalBytes int64
	totalFiles int
	paths      []string
	sizes      []int64
	active     []atomic.Bool
}

func (p *progress) bytes() int64 {
	var sum int64
	for i := range p.perFile {
		sum += p.perFile[i].Load()
	}
	return sum
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(1024), 0
	for n/div >= 1024 && exp < 4 {
		div *= 1024
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func formatDuration(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	s := int64(sec + 0.5)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	default:
		return fmt.Sprintf("%dh%02dm", s/3600, (s%3600)/60)
	}
}

func shortPath(p string, max int) string {
	p = strings.TrimLeft(p, "/")
	r := []rune(p)
	if len(r) <= max {
		return p
	}
	br := []rune(path.Base(p))
	if len(br)+4 <= max {
		return ".../" + string(br)
	}
	if max <= 3 {
		return string(r[len(r)-max:])
	}
	return "..." + string(r[len(r)-(max-3):])
}

type activeRow struct {
	index   int
	name    string
	cur     int64
	size    int64
	percent int
	status  string
}

func activeRows(p *progress, max int) []activeRow {
	var rows []activeRow
	for i := range p.active {
		if !p.active[i].Load() {
			continue
		}
		cur, size := p.perFile[i].Load(), p.sizes[i]
		pct := 100
		if size > 0 {
			pct = int(cur * 100 / size)
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
		}
		rows = append(rows, activeRow{
			index:   i,
			name:    shortPath(p.paths[i], maxPathRunes),
			cur:     cur,
			size:    size,
			percent: pct,
			status:  sizeStatus(cur, size),
		})
	}
	sort.SliceStable(rows, func(a, b int) bool {
		ra, rb := rows[a].size-rows[a].cur, rows[b].size-rows[b].cur
		if ra != rb {
			return ra > rb
		}
		return rows[a].index < rows[b].index
	})
	if len(rows) > max {
		rows = rows[:max]
	}
	return rows
}

func totalLine(p *progress, elapsed time.Duration) string {
	cur := p.bytes()
	pct := 100.0
	if p.totalBytes > 0 {
		pct = float64(cur) * 100 / float64(p.totalBytes)
	}
	speed := 0.0
	if sec := elapsed.Seconds(); sec > 0 {
		speed = float64(cur) / sec
	}
	eta := "?"
	remaining := p.totalBytes - cur
	switch {
	case remaining <= 0:
		eta = "0s"
	case speed > 0:
		eta = formatDuration(float64(remaining) / speed)
	}
	width := len(strconv.Itoa(p.totalFiles))
	return fmt.Sprintf("[%*d/%d] %s / %s  %.1f%%  %s/s  ETA %s",
		width, p.done.Load(), p.totalFiles, formatBytes(cur), formatBytes(p.totalBytes), pct, formatBytes(int64(speed)), eta)
}

func sizeStatus(cur, size int64) string {
	a, b := formatBytes(cur), formatBytes(size)
	if i := strings.LastIndexByte(a, ' '); i >= 0 && strings.HasSuffix(b, a[i:]) {
		return a[:i] + "/" + b
	}
	return a + "/" + b
}

func progressBlock(p *progress, elapsed time.Duration) []string {
	rows := activeRows(p, maxActiveRows)
	lines := []string{totalLine(p, elapsed)}
	if len(rows) == 0 {
		return append(lines, "active: none")
	}
	lines = append(lines, "active:")
	statusWidth := 0
	for _, r := range rows {
		if len(r.status) > statusWidth {
			statusWidth = len(r.status)
		}
	}
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("  %3d%%  %*s  %s", r.percent, statusWidth, r.status, r.name))
	}
	return lines
}

type tickMsg time.Time

type uiModel struct {
	p      *progress
	start  time.Time
	errs   <-chan error
	done   <-chan struct{}
	cancel func()
}

func waitTick() tea.Cmd {
	return tea.Tick(250*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m uiModel) Init() tea.Cmd { return waitTick() }

func drainErrors(ch <-chan error) []any {
	var out []any
	for {
		select {
		case err := <-ch:
			out = append(out, "error: "+err.Error())
		default:
			return out
		}
	}
}

func (m uiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.cancel()
		}
	case tickMsg:
		errLines := drainErrors(m.errs)
		select {
		case <-m.done:
			if len(errLines) > 0 {
				return m, tea.Sequence(tea.Println(errLines...), tea.Quit)
			}
			return m, tea.Quit
		default:
		}
		cmds := []tea.Cmd{waitTick()}
		if len(errLines) > 0 {
			cmds = append(cmds, tea.Println(errLines...))
		}
		return m, tea.Batch(cmds...)
	}
	return m, nil
}

func (m uiModel) View() tea.View {
	return tea.NewView(strings.Join(progressBlock(m.p, time.Since(m.start)), "\n"))
}

func printPlainBlock(p *progress, start time.Time) {
	fmt.Fprintln(os.Stderr, strings.Join(progressBlock(p, time.Since(start)), "\n"))
}

func parseProxy(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid proxy URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h", "socks4", "socks4a":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (use http, https, socks4, socks4a, socks5, or socks5h)", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("%s proxy URL is missing a host", u.Scheme)
	}
	if u.Port() == "" {
		return nil, fmt.Errorf("%s proxy URL is missing a port", u.Scheme)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("proxy URL must not have a path, query, or fragment")
	}
	if u.Scheme == "socks4" || u.Scheme == "socks4a" {
		if u.User != nil {
			if _, ok := u.User.Password(); ok {
				return nil, errors.New("socks4 proxy does not support password authentication")
			}
		}
	}
	return u, nil
}

func newHTTPTransport(jobs int, proxyURL *url.URL) *http.Transport {
	t := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		MaxConnsPerHost:       jobs,
		MaxIdleConnsPerHost:   jobs,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if proxyURL == nil {
		return t
	}
	if proxyURL.Scheme == "socks4" || proxyURL.Scheme == "socks4a" {
		userID := ""
		if proxyURL.User != nil {
			userID = proxyURL.User.Username()
		}
		d := socks4Dialer{
			proxy:     net.JoinHostPort(proxyURL.Hostname(), proxyURL.Port()),
			userID:    userID,
			remoteDNS: proxyURL.Scheme == "socks4a",
		}
		t.Proxy = nil
		t.DialContext = d.DialContext
		return t
	}
	t.Proxy = http.ProxyURL(proxyURL)
	return t
}

type socks4Dialer struct {
	proxy     string
	userID    string
	remoteDNS bool
}

func (d socks4Dialer) DialContext(ctx context.Context, _, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid target port %q", portStr)
	}
	var ip [4]byte
	domain := ""
	if parsed := net.ParseIP(host); parsed != nil {
		v4 := parsed.To4()
		if v4 == nil {
			return nil, errors.New("socks4 proxy does not support IPv6 targets")
		}
		copy(ip[:], v4)
	} else if d.remoteDNS {
		if len(host) > 255 {
			return nil, errors.New("socks4a target hostname too long")
		}
		domain = host
		ip = [4]byte{0, 0, 0, 1}
	} else {
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("socks4: no IPv4 address for %s", host)
		}
		copy(ip[:], ips[0].To4())
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.proxy)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	if dl, has := ctx.Deadline(); has {
		conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	req := []byte{4, 1, byte(port >> 8), byte(port), ip[0], ip[1], ip[2], ip[3]}
	req = append(req, d.userID...)
	req = append(req, 0)
	if domain != "" {
		req = append(req, domain...)
		req = append(req, 0)
	}
	if _, err := conn.Write(req); err != nil {
		return nil, err
	}
	var rep [8]byte
	if _, err := io.ReadFull(conn, rep[:]); err != nil {
		return nil, err
	}
	if rep[1] != 0x5a {
		return nil, fmt.Errorf("socks4 proxy rejected connection (code %d)", rep[1])
	}
	if !stop() && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	conn.SetDeadline(time.Time{})
	ok = true
	return conn, nil
}

func main() {
	os.Exit(run())
}

func run() int {
	out := flag.String("out", "", "destination directory (required)")
	jobs := flag.Int("jobs", 8, "parallel downloads")
	proxy := flag.String("proxy", "", "proxy URL: http, https, socks4, socks4a, socks5, or socks5h")
	showVersion := flag.Bool("version", false, "print resolved game version and exit")
	flag.Parse()

	if flag.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument: %s\n", flag.Arg(0))
		flag.Usage()
		return 2
	}
	if *jobs < 1 {
		fmt.Fprintln(os.Stderr, "-jobs must be at least 1")
		return 2
	}
	proxyURL, err := parseProxy(*proxy)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if !*showVersion && *out == "" {
		fmt.Fprintln(os.Stderr, "-out is required")
		flag.Usage()
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	hc := &http.Client{Transport: newHTTPTransport(*jobs, proxyURL)}

	fmt.Fprintln(os.Stderr, "resolving latest Arknights global PC release...")
	rel, err := resolve(ctx, hc)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	files, err := dedupeFiles(rel.files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	unique := *rel
	unique.files = files
	total, err := releaseSize(&unique)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if *showVersion {
		fmt.Printf("version: %s\nfiles: %d\nsize: %s (%d bytes)\nmanifest path: %s\n",
			rel.version, len(files), formatBytes(total), total, rel.basis)
		return 0
	}

	root, err := filepath.Abs(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Arknights %s: %d files, %s\n", rel.version, len(files), formatBytes(total))
	fmt.Fprintf(os.Stderr, "destination: %s\n", root)
	fmt.Fprintln(os.Stderr, "checking installed files...")
	plan, err := planDownloads(ctx, root, files, *jobs)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr, "cancelled; rerun to resume")
		} else {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		return 1
	}
	if len(plan.pending) == 0 {
		fmt.Fprintf(os.Stderr, "already up to date: %d files verified\n", plan.unchanged)
		return 0
	}
	fmt.Fprintf(os.Stderr, "%d unchanged, %d replaced, %d new; downloading %s in %d file(s)\n",
		plan.unchanged, plan.replaced, plan.added, formatBytes(plan.bytes), len(plan.pending))

	p := &progress{
		perFile:    make([]atomic.Int64, len(plan.pending)),
		totalFiles: len(plan.pending),
		totalBytes: plan.bytes,
		paths:      make([]string, len(plan.pending)),
		sizes:      make([]int64, len(plan.pending)),
		active:     make([]atomic.Bool, len(plan.pending)),
	}
	for j, pf := range plan.pending {
		p.paths[j] = strings.TrimLeft(files[pf.index].Path, "/")
		p.sizes[j] = pf.size
		p.perFile[j].Store(pf.start)
	}
	live := isatty.IsTerminal(os.Stderr.Fd())
	start := time.Now()

	work := make(chan int, len(plan.pending))
	for j := range plan.pending {
		work <- j
	}
	close(work)

	errCh := make(chan error, len(plan.pending))
	var wg sync.WaitGroup
	var failed atomic.Int64
	for w := 0; w < *jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				if ctx.Err() != nil {
					return
				}
				p.active[j].Store(true)
				err := downloadOne(ctx, hc, root, files[plan.pending[j].index], rel.source, rel.baseURLs, &p.perFile[j])
				p.active[j].Store(false)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					failed.Add(1)
					if live {
						errCh <- err
					} else {
						fmt.Fprintf(os.Stderr, "error: %v\n", err)
					}
					continue
				}
				p.done.Add(1)
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	if live {
		opts := []tea.ProgramOption{
			tea.WithOutput(os.Stderr),
			tea.WithInput(nil),
			tea.WithoutSignalHandler(),
		}
		if isatty.IsTerminal(os.Stdin.Fd()) {
			opts[1] = tea.WithInput(os.Stdin)
		}
		m := uiModel{p: p, start: start, errs: errCh, done: done, cancel: stop}
		if _, err := tea.NewProgram(m, opts...).Run(); err != nil {
			fmt.Fprintln(os.Stderr, "progress error:", err)
			stop()
		}
		wg.Wait()
	} else {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
	wait:
		for {
			select {
			case <-ticker.C:
				printPlainBlock(p, start)
			case <-done:
				break wait
			}
		}
		printPlainBlock(p, start)
	}

	if ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "cancelled; rerun to resume")
		return 1
	}
	if n := failed.Load(); n > 0 {
		fmt.Fprintf(os.Stderr, "%d file(s) failed; rerun to resume\n", n)
		return 1
	}
	fmt.Fprintln(os.Stderr, "done")
	return 0
}
