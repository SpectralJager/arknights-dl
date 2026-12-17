package main

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"encoding/base64"
	"fmt"
	"hash/crc64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCRC64FileMatchesXZ(t *testing.T) {
	name := filepath.Join(t.TempDir(), "vector")
	if err := os.WriteFile(name, []byte("123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := crc64File(name)
	if err != nil {
		t.Fatal(err)
	}
	const want = uint64(0x995dc9bbdf1939fa)
	if got != want {
		t.Fatalf("crc64 = %016x, want %016x", got, want)
	}
}

func TestRelPath(t *testing.T) {
	root := t.TempDir()
	for _, in := range []string{"/Arknights.exe", "//Arknights_Data/a b/[uc]x.ab"} {
		rel, err := relPath(in)
		if err != nil {
			t.Fatalf("relPath(%q): %v", in, err)
		}
		if filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
			t.Fatalf("relPath(%q) = %q", in, rel)
		}
		full, err := localPath(root, in)
		if err != nil {
			t.Fatalf("localPath(%q): %v", in, err)
		}
		if !strings.HasPrefix(full, root+string(filepath.Separator)) {
			t.Fatalf("localPath(%q) = %q outside %q", in, full, root)
		}
	}
	for _, in := range []string{"/../etc/passwd", "//Arknights_Data/../../x", "", "/", "a/./../b", `\\server\share`, "/a/\x00b"} {
		if _, err := relPath(in); err == nil {
			t.Fatalf("relPath(%q) succeeded, want error", in)
		}
	}
}

func TestFileURL(t *testing.T) {
	base := "https://launcher-pkg-ark-en.yo-star.com"
	src := "/Arknights_EN-043.0.0-game"
	cases := map[string]string{
		"//Arknights.exe": base + "/Arknights_EN-043.0.0-game/Arknights.exe",
		"//Arknights_Data/StreamingAssets/AB/Windows/[uc]shaders.ab": base + "/Arknights_EN-043.0.0-game/Arknights_Data/StreamingAssets/AB/Windows/%5Buc%5Dshaders.ab",
		"//Arknights_Data/Vuplex WebView.vuplex":                     base + "/Arknights_EN-043.0.0-game/Arknights_Data/Vuplex%20WebView.vuplex",
	}
	for in, want := range cases {
		got, err := fileURL(base, src, in)
		if err != nil {
			t.Fatalf("fileURL(%q): %v", in, err)
		}
		if got != want {
			t.Fatalf("fileURL(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := fileURL("not-a-url", src, "/x"); err == nil {
		t.Fatal("fileURL accepted invalid base")
	}
}

func entryAt(path string, content []byte) fileEntry {
	return fileEntry{
		Path: path,
		Hash: strconv.FormatUint(crc64.Checksum(content, crcTable), 10),
		Size: sizeValue(strconv.Itoa(len(content))),
	}
}

func testEntry(content []byte) fileEntry {
	return entryAt("//dir/file.bin", content)
}

func TestDownloadOneResumesAndSkipsComplete(t *testing.T) {
	content := []byte("hello arknights, resumable download")
	var hits atomic.Int32
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/game/dir/file.bin" {
			http.NotFound(w, r)
			return
		}
		rng := r.Header.Get("Range")
		mu.Lock()
		ranges = append(ranges, rng)
		mu.Unlock()
		if strings.HasPrefix(rng, "bytes=") {
			start, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if err != nil || start < 0 || start >= len(content) {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(content)-1, len(content)))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(content[start:])
			return
		}
		w.Write(content)
	}))
	defer srv.Close()

	root := t.TempDir()
	full := filepath.Join(root, "dir", "file.bin")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	const start = 6
	if err := os.WriteFile(full+".part", content[:start], 0o644); err != nil {
		t.Fatal(err)
	}
	var counter atomic.Int64
	e := testEntry(content)
	if err := downloadOne(context.Background(), srv.Client(), root, e, "/game", []string{srv.URL}, &counter); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("file = %q, want %q", got, content)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1", hits.Load())
	}
	mu.Lock()
	firstRange := ranges[0]
	mu.Unlock()
	if firstRange != fmt.Sprintf("bytes=%d-", start) {
		t.Fatalf("Range = %q, want bytes=%d-", firstRange, start)
	}
	if counter.Load() != int64(len(content)) {
		t.Fatalf("counter = %d, want %d", counter.Load(), len(content))
	}
	if _, err := os.Stat(full + ".part"); !os.IsNotExist(err) {
		t.Fatalf("part file still exists: %v", err)
	}

	if err := downloadOne(context.Background(), srv.Client(), root, e, "/game", []string{srv.URL}, &counter); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits after valid file = %d, want 1", hits.Load())
	}
}

func TestDownloadOneRestartsWhenRangeIgnored(t *testing.T) {
	content := []byte("fresh content from a server that ignores Range")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(content)
	}))
	defer srv.Close()

	root := t.TempDir()
	full := filepath.Join(root, "dir", "file.bin")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full+".part", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	var counter atomic.Int64
	if err := downloadOne(context.Background(), srv.Client(), root, testEntry(content), "/game", []string{srv.URL}, &counter); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Fatalf("file = %q, want %q", got, content)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1", hits.Load())
	}
	if counter.Load() != int64(len(content)) {
		t.Fatalf("counter = %d, want %d", counter.Load(), len(content))
	}
}

func TestDedupeFiles(t *testing.T) {
	entries := []fileEntry{
		{Path: "//Arknights.exe", Hash: "7513237676524996302", Size: "675304"},
		{Path: "/Arknights.exe", Hash: "7513237676524996302", Size: "675304"},
		{Path: "//Arknights_Data/empty", Hash: "0", Size: "0"},
	}
	files, err := dedupeFiles(entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("len = %d, want 2", len(files))
	}
	if files[0].Path != "//Arknights.exe" || files[1].Path != "//Arknights_Data/empty" {
		t.Fatalf("files = %+v", files)
	}
	conflict := []fileEntry{
		{Path: "//a", Hash: "1", Size: "2"},
		{Path: "/a", Hash: "3", Size: "2"},
	}
	if _, err := dedupeFiles(conflict); err == nil {
		t.Fatal("conflicting duplicates accepted")
	}
}

func TestDownloadOneKeepsExistingFileWhenReplaceFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	defer srv.Close()

	root := t.TempDir()
	full := filepath.Join(root, "dir", "file.bin")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte("old version")
	if err := os.WriteFile(full, old, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	var counter atomic.Int64
	err := downloadOne(ctx, srv.Client(), root, testEntry([]byte("new version")), "/game", []string{srv.URL}, &counter)
	if err == nil {
		t.Fatal("download succeeded despite failing server")
	}
	got, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(old) {
		t.Fatalf("existing file = %q, want %q", got, old)
	}
}

func TestPlanDownloadsUpdatesOnlyMissingOrChangedFiles(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	unchanged := []byte("already current")
	replacedOld := []byte("old content")
	replacedNew := []byte("replacement content")
	fresh := []byte("brand new file")
	resume := []byte("resume this download")
	const resumeStart = 7
	write("unchanged.bin", unchanged)
	write("replaced.bin", replacedOld)
	write("resume.bin.part", resume[:resumeStart])
	write("user.txt", []byte("keep me"))

	entries := []fileEntry{
		entryAt("//unchanged.bin", unchanged),
		entryAt("//replaced.bin", replacedNew),
		entryAt("//fresh.bin", fresh),
		entryAt("//resume.bin", resume),
	}
	plan, err := planDownloads(context.Background(), root, entries, 4)
	if err != nil {
		t.Fatal(err)
	}
	if plan.unchanged != 1 || plan.replaced != 1 || plan.added != 2 {
		t.Fatalf("counts = %d unchanged, %d replaced, %d new", plan.unchanged, plan.replaced, plan.added)
	}
	wantPending := []plannedFile{
		{index: 1, size: int64(len(replacedNew))},
		{index: 2, size: int64(len(fresh))},
		{index: 3, size: int64(len(resume)), start: resumeStart},
	}
	wantBytes := int64(len(replacedNew) + len(fresh) + len(resume))
	if plan.bytes != wantBytes {
		t.Fatalf("plan bytes = %d, want %d", plan.bytes, wantBytes)
	}
	if len(plan.pending) != len(wantPending) {
		t.Fatalf("pending = %+v", plan.pending)
	}
	for i, want := range wantPending {
		if plan.pending[i] != want {
			t.Fatalf("pending[%d] = %+v, want %+v", i, plan.pending[i], want)
		}
	}

	bodies := map[string][]byte{
		"/game/replaced.bin": replacedNew,
		"/game/fresh.bin":    fresh,
		"/game/resume.bin":   resume,
	}
	var mu sync.Mutex
	requests := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path] = r.Header.Get("Range")
		mu.Unlock()
		data, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		start := 0
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
			if err != nil || n < 0 || n >= len(data) {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			start = n
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
			w.WriteHeader(http.StatusPartialContent)
		}
		w.Write(data[start:])
	}))
	defer srv.Close()

	for _, pf := range plan.pending {
		var counter atomic.Int64
		if err := downloadOne(context.Background(), srv.Client(), root, entries[pf.index], "/game", []string{srv.URL}, &counter); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != len(bodies) {
		t.Fatalf("requests = %v, want only %d pending files", requests, len(bodies))
	}
	for path, wantRange := range map[string]string{
		"/game/replaced.bin": "",
		"/game/fresh.bin":    "",
		"/game/resume.bin":   fmt.Sprintf("bytes=%d-", resumeStart),
	} {
		gotRange, ok := requests[path]
		if !ok {
			t.Fatalf("no request for %s; requests = %v", path, requests)
		}
		if gotRange != wantRange {
			t.Fatalf("Range for %s = %q, want %q", path, gotRange, wantRange)
		}
	}
	for rel, want := range map[string]string{
		"unchanged.bin": string(unchanged),
		"replaced.bin":  string(replacedNew),
		"fresh.bin":     string(fresh),
		"resume.bin":    string(resume),
		"user.txt":      "keep me",
	} {
		got, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", rel, got, want)
		}
	}
}

func TestPlanDownloadsAllCurrent(t *testing.T) {
	root := t.TempDir()
	content := []byte("already here")
	full := filepath.Join(root, "dir", "file.bin")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := planDownloads(context.Background(), root, []fileEntry{testEntry(content)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.pending) != 0 || plan.unchanged != 1 || plan.bytes != 0 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestDownloadOneCreatesEmptyFile(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer srv.Close()

	root := t.TempDir()
	full := filepath.Join(root, "Arknights_Data", "empty")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full+".part", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	var counter atomic.Int64
	e := fileEntry{Path: "//Arknights_Data/empty", Hash: "0", Size: "0"}
	if err := downloadOne(context.Background(), srv.Client(), root, e, "/game", []string{srv.URL}, &counter); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 {
		t.Fatalf("size = %d, want 0", st.Size())
	}
	if _, err := os.Stat(full + ".part"); !os.IsNotExist(err) {
		t.Fatalf("part file still exists: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server hits = %d, want 0", hits.Load())
	}
	if counter.Load() != 0 {
		t.Fatalf("counter = %d, want 0", counter.Load())
	}
}

func TestShortPath(t *testing.T) {
	if got := shortPath("//Arknights.exe", maxPathRunes); got != "Arknights.exe" {
		t.Fatalf("short path = %q", got)
	}
	long := "//Arknights_Data/Plugins/x86_64/VuplexWebViewChromium/libcef.dll"
	if got := shortPath(long, maxPathRunes); got != ".../libcef.dll" {
		t.Fatalf("long path = %q", got)
	}
	base := "//" + strings.Repeat("a", 60) + ".bin"
	got := shortPath(base, 20)
	if r := []rune(got); len(r) != 20 || !strings.HasPrefix(got, "...") || !strings.HasSuffix(got, ".bin") {
		t.Fatalf("truncated path = %q (len %d)", got, len(r))
	}
}

func TestSizeStatus(t *testing.T) {
	cases := []struct {
		cur, size int64
		want      string
	}{
		{54 << 20, 227 << 20, "54.0/227.0 MiB"},
		{512, 2048, "512 B/2.0 KiB"},
		{0, 0, "0/0 B"},
	}
	for _, c := range cases {
		if got := sizeStatus(c.cur, c.size); got != c.want {
			t.Fatalf("sizeStatus(%d, %d) = %q, want %q", c.cur, c.size, got, c.want)
		}
	}
}

func TestProgressBlockOrdersActiveByRemainingSize(t *testing.T) {
	p := &progress{
		perFile:    make([]atomic.Int64, 3),
		done:       atomic.Int64{},
		totalFiles: 4,
		totalBytes: 300 << 20,
		paths: []string{
			"//Arknights_Data/Plugins/x86_64/VuplexWebViewChromium/libcef.dll",
			"//CefView/libcef.dll",
			"//GameAssembly.dll",
		},
		sizes:  []int64{200 << 20, 100 << 20, 150 << 20},
		active: make([]atomic.Bool, 3),
	}
	for i := range p.active {
		p.active[i].Store(true)
	}
	p.done.Store(1)
	p.perFile[0].Store(50 << 20) // 150 MiB remaining
	p.perFile[1].Store(0)        // 100 MiB remaining
	p.perFile[2].Store(10 << 20) // 140 MiB remaining

	block := progressBlock(p, 10*time.Second)
	if len(block) != 5 {
		t.Fatalf("block = %q", block)
	}
	wantTotal := "[1/4] 60.0 MiB / 300.0 MiB  20.0%  6.0 MiB/s  ETA 40s"
	if block[0] != wantTotal {
		t.Fatalf("total line = %q, want %q", block[0], wantTotal)
	}
	if block[1] != "active:" {
		t.Fatalf("active header = %q", block[1])
	}
	wantRows := []string{
		"   25%  50.0/200.0 MiB  .../libcef.dll",
		"    6%  10.0/150.0 MiB  GameAssembly.dll",
		"    0%   0 B/100.0 MiB  CefView/libcef.dll",
	}
	for i, want := range wantRows {
		if block[i+2] != want {
			t.Fatalf("row %d = %q, want %q", i, block[i+2], want)
		}
	}

	for i := range p.active {
		p.active[i].Store(false)
	}
	if got := progressBlock(p, time.Second); len(got) != 2 || got[1] != "active: none" {
		t.Fatalf("idle block = %q", got)
	}
}

func TestActiveRowsCapsAtTen(t *testing.T) {
	p := &progress{
		perFile: make([]atomic.Int64, 12),
		paths:   make([]string, 12),
		sizes:   make([]int64, 12),
		active:  make([]atomic.Bool, 12),
	}
	for i := range p.active {
		p.active[i].Store(true)
		p.paths[i] = fmt.Sprintf("file%d.bin", i)
		p.sizes[i] = int64(i+1) << 20
	}
	rows := activeRows(p, maxActiveRows)
	if len(rows) != maxActiveRows {
		t.Fatalf("rows = %d, want %d", len(rows), maxActiveRows)
	}
	for i, r := range rows {
		if r.name != fmt.Sprintf("file%d.bin", 11-i) {
			t.Fatalf("row %d = %q, want largest-first", i, r.name)
		}
	}
}

func TestUIModelQuitsWhenWorkersDone(t *testing.T) {
	done := make(chan struct{})
	close(done)
	m := uiModel{
		p:    &progress{},
		errs: make(chan error, 1),
		done: done,
	}
	_, cmd := m.Update(tickMsg{})
	if cmd == nil {
		t.Fatal("no quit command")
	}
	if msg := cmd(); msg != nil {
		if _, ok := msg.(tea.QuitMsg); !ok {
			t.Fatalf("cmd returned %T, want tea.QuitMsg", msg)
		}
	} else {
		t.Fatal("cmd returned nil")
	}
}

func TestParseProxy(t *testing.T) {
	if u, err := parseProxy(""); u != nil || err != nil {
		t.Fatalf("empty proxy = %v, %v", u, err)
	}
	for raw, want := range map[string]string{
		"http://user:pass@127.0.0.1:8080":     "http",
		"HTTPS://proxy.test:8443":             "https",
		"socks5://user:p%40ss@127.0.0.1:1080": "socks5",
		"socks5h://127.0.0.1:1080":            "socks5h",
		"socks4://user@127.0.0.1:1080":        "socks4",
		"socks4a://127.0.0.1:1080/":           "socks4a",
	} {
		u, err := parseProxy(raw)
		if err != nil {
			t.Fatalf("parseProxy(%q): %v", raw, err)
		}
		if u.Scheme != want {
			t.Fatalf("parseProxy(%q) scheme = %q, want %q", raw, u.Scheme, want)
		}
	}
	for _, raw := range []string{
		"ftp://host:21",
		"http://host",
		"http://:8080",
		"http://host:8080/path",
		"http://host:8080?x=1",
		"not a url",
		"socks4://user:pass@host:1080",
		"http://user:s3cret@host:bad",
	} {
		_, err := parseProxy(raw)
		if err == nil {
			t.Fatalf("parseProxy(%q) succeeded, want error", raw)
		}
		if strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("parseProxy(%q) leaked password: %v", raw, err)
		}
	}
}

func TestProxyTransportConfig(t *testing.T) {
	req, err := http.NewRequest("GET", "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr := newHTTPTransport(4, nil); tr.Proxy == nil || tr.DialContext != nil {
		t.Fatal("default transport should use environment proxy")
	}
	for _, raw := range []string{
		"http://user:pass@proxy.test:8080",
		"https://user:pass@proxy.test:8443",
		"socks5://user:pass@proxy.test:1080",
		"socks5h://user:pass@proxy.test:1080",
	} {
		u, err := parseProxy(raw)
		if err != nil {
			t.Fatal(err)
		}
		tr := newHTTPTransport(4, u)
		got, err := tr.Proxy(req)
		if err != nil || got != u {
			t.Fatalf("%s: proxy = %v, %v; want %v", raw, got, err, u)
		}
	}
}

func TestHTTPProxyRouting(t *testing.T) {
	var gotAuth, gotHost, gotPath string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Proxy-Authorization")
		gotHost = r.URL.Host
		gotPath = r.URL.Path
		io.WriteString(w, "via proxy")
	}))
	defer proxy.Close()

	u, err := parseProxy(strings.Replace(proxy.URL, "http://", "http://user:pass@", 1))
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: newHTTPTransport(2, u)}
	resp, err := hc.Get("http://game.invalid/dir/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "via proxy" {
		t.Fatalf("body = %q", body)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if gotAuth != wantAuth || gotHost != "game.invalid" || gotPath != "/dir/file.bin" {
		t.Fatalf("proxy saw auth=%q host=%q path=%q", gotAuth, gotHost, gotPath)
	}
}

type socks4Request struct {
	ip     [4]byte
	user   string
	domain string
}

func readNul(r io.Reader) string {
	var out []byte
	var b [1]byte
	for {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return ""
		}
		if b[0] == 0 {
			return string(out)
		}
		out = append(out, b[0])
	}
}

func startSOCKS4Proxy(t *testing.T, target string) (string, <-chan socks4Request) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	reqs := make(chan socks4Request, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var hdr [8]byte
				if _, err := io.ReadFull(c, hdr[:]); err != nil {
					return
				}
				req := socks4Request{user: readNul(c)}
				copy(req.ip[:], hdr[4:8])
				if hdr[4] == 0 && hdr[5] == 0 && hdr[6] == 0 && hdr[7] != 0 {
					req.domain = readNul(c)
				}
				reqs <- req
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				if _, err := c.Write([]byte{0, 90, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				go io.Copy(up, c)
				io.Copy(c, up)
			}(c)
		}
	}()
	return ln.Addr().String(), reqs
}

func TestSOCKS4ProxyRouting(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "through socks4")
	}))
	defer target.Close()

	t.Run("socks4a sends hostname and userid", func(t *testing.T) {
		proxyAddr, reqs := startSOCKS4Proxy(t, target.Listener.Addr().String())
		u, err := parseProxy("socks4a://alice@" + proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		hc := &http.Client{Transport: newHTTPTransport(2, u)}
		resp, err := hc.Get("http://game.invalid/file.bin")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "through socks4" {
			t.Fatalf("body = %q", body)
		}
		req := <-reqs
		if req.user != "alice" || req.domain != "game.invalid" || req.ip != [4]byte{0, 0, 0, 1} {
			t.Fatalf("handshake = %+v", req)
		}
	})

	t.Run("socks4 sends IPv4", func(t *testing.T) {
		proxyAddr, reqs := startSOCKS4Proxy(t, target.Listener.Addr().String())
		u, err := parseProxy("socks4://" + proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		hc := &http.Client{Transport: newHTTPTransport(2, u)}
		resp, err := hc.Get("http://" + target.Listener.Addr().String() + "/file.bin")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "through socks4" {
			t.Fatalf("body = %q", body)
		}
		req := <-reqs
		if req.user != "" || req.domain != "" || req.ip != [4]byte{127, 0, 0, 1} {
			t.Fatalf("handshake = %+v", req)
		}
	})
}
