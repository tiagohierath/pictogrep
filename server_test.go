package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testHTTPServer(t *testing.T) (*application, *httptest.Server) {
	t.Helper()
	app := testApplication(t)
	handler, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(handler.routes())
	t.Cleanup(httpServer.Close)
	return app, httpServer
}

func responseJSON(t *testing.T, response *http.Response) map[string]any {
	t.Helper()
	defer response.Body.Close()
	var value map[string]any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestLocalRequestProtection(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	tests := []struct {
		name      string
		method    string
		host      string
		origin    string
		fetchSite string
		status    int
	}{
		{name: "local page", method: http.MethodGet, host: "127.0.0.1:8765", status: http.StatusNoContent},
		{name: "non-local host", method: http.MethodGet, host: "pictogrep.attacker.example", status: http.StatusForbidden},
		{name: "same origin mutation", method: http.MethodPost, host: "127.0.0.1:8765", origin: "http://127.0.0.1:8765", status: http.StatusNoContent},
		{name: "localhost origin", method: http.MethodPost, host: "localhost:8765", origin: "http://localhost:8765", status: http.StatusNoContent},
		{name: "CLI mutation", method: http.MethodPost, host: "127.0.0.1:8765", status: http.StatusNoContent},
		{name: "foreign origin", method: http.MethodPost, host: "127.0.0.1:8765", origin: "https://attacker.example", status: http.StatusForbidden},
		{name: "wrong local port", method: http.MethodPost, host: "127.0.0.1:8765", origin: "http://127.0.0.1:9999", status: http.StatusForbidden},
		{name: "null origin", method: http.MethodDelete, host: "127.0.0.1:8765", origin: "null", status: http.StatusForbidden},
		{name: "cross-site fetch", method: http.MethodPost, host: "127.0.0.1:8765", fetchSite: "cross-site", status: http.StatusForbidden},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, "http://"+test.host+"/api/app/index", nil)
			request.Host = test.host
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			if test.fetchSite != "" {
				request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("status=%d, want %d", response.Code, test.status)
			}
		})
	}
}

func TestBrowserPagesCannotBeFramed(t *testing.T) {
	app := testApplication(t)
	server, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	if response.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("X-Frame-Options=%q, want DENY", response.Header().Get("X-Frame-Options"))
	}
	if policy := response.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "frame-ancestors 'none'") {
		t.Fatalf("Content-Security-Policy=%q, want frame-ancestors protection", policy)
	}
}

func TestBrowserPagesAreCrossOriginIsolated(t *testing.T) {
	app := testApplication(t)
	server, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/", nil)
	response := httptest.NewRecorder()
	server.routes().ServeHTTP(response, request)
	// Both halves have to be there or the browser withholds SharedArrayBuffer,
	// and the bundled runtime silently prepares pictures on one thread.
	for header, want := range map[string]string{
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Embedder-Policy": "credentialless",
		"Cross-Origin-Resource-Policy": "same-origin",
	} {
		if value := response.Header().Get(header); value != want {
			t.Fatalf("%s=%q, want %q", header, value, want)
		}
	}
}

func TestBrowserBackgroundLogEndpoint(t *testing.T) {
	_, server := testHTTPServer(t)
	response, err := http.Post(server.URL+"/api/app/log", "application/json", strings.NewReader(`{
		"level":"warning","event":"search-index-image","message":"could not load preview","path":"/pictures/example.jpg"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("background log status=%d, want %d", response.StatusCode, http.StatusNoContent)
	}
}

func TestEmbeddedBrowserAndStoryboardPages(t *testing.T) {
	_, server := testHTTPServer(t)
	for _, path := range []string{"/", "/practice", "/assets/app.js", "/assets/app.css", "/assets/pictogrep.png"} {
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != 200 || len(body) < 100 {
			t.Fatalf("%s: status=%d bytes=%d", path, response.StatusCode, len(body))
		}
	}
}

func TestEmbeddedAIRuntimeIsLocalAndPinned(t *testing.T) {
	_, server := testHTTPServer(t)
	response, err := http.Get(server.URL + "/api/app/state")
	if err != nil {
		t.Fatal(err)
	}
	state := responseJSON(t, response)
	model := state["embeddingModel"].(map[string]any)
	if model["key"] != defaultEmbeddingModel.Key || model["backend"] != defaultEmbeddingModel.Backend ||
		model["modelId"] != defaultEmbeddingModel.ModelID || model["revision"] != defaultEmbeddingModel.Revision ||
		model["dimensions"] != float64(defaultEmbeddingModel.Dimensions) {
		t.Fatalf("server published unexpected embedding model: %#v", model)
	}
	searchIndex := state["searchIndex"].(map[string]any)
	if searchIndex["automatic"] != true || searchIndex["indexed"] != float64(0) || searchIndex["total"] != float64(0) {
		t.Fatalf("server published unexpected search index state: %#v", searchIndex)
	}
	plugins := state["plugins"].(map[string]any)
	commandPalette := plugins["commandPalette"].(map[string]any)
	if commandPalette["enabled"] != false {
		t.Fatalf("command palette should be disabled by default: %#v", commandPalette)
	}
	assets := []struct {
		path        string
		contentType string
		minimumSize int64
	}{
		{path: "/assets/transformers.web.min.js", contentType: "text/javascript", minimumSize: 400_000},
		{path: "/assets/ort.wasm.bundle.min.mjs", contentType: "text/javascript", minimumSize: 40_000},
		{path: "/assets/ort-wasm-simd-threaded.mjs", contentType: "text/javascript", minimumSize: 20_000},
		{path: "/assets/ort-wasm-simd-threaded.wasm", contentType: "application/wasm", minimumSize: 11_000_000},
		{path: "/licenses", contentType: "text/plain", minimumSize: 300_000},
	}
	for _, asset := range assets {
		request, _ := http.NewRequest(http.MethodHead, server.URL+asset.path, nil)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), asset.contentType) || response.ContentLength < asset.minimumSize {
			t.Errorf("%s: status=%d type=%q size=%d", asset.path, response.StatusCode, response.Header.Get("Content-Type"), response.ContentLength)
		}
	}

	response, err = http.Get(server.URL + "/assets/ai-worker.js")
	if err != nil {
		t.Fatal(err)
	}
	worker, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	source := string(worker)
	if strings.Contains(source, "cdn.jsdelivr.net") || !strings.Contains(source, `from "./transformers.web.min.js"`) || !strings.Contains(source, "embeddingBackends") {
		t.Fatal("AI worker does not use the local runtime and embedding backend boundary")
	}
	runtime, err := embeddedFiles.ReadFile("web/transformers.web.min.js")
	if err != nil {
		t.Fatal(err)
	}
	runtimeSource := string(runtime[:min(len(runtime), 256)])
	if strings.Contains(runtimeSource, `from"onnxruntime-`) || !strings.Contains(runtimeSource, `from"./ort.wasm.bundle.min.mjs"`) {
		t.Fatal("browser AI runtime contains an unresolved package import")
	}
}

func TestBrowserSmoke(t *testing.T) {
	browser := ""
	if configured := os.Getenv("PICTOGREP_BROWSER"); configured != "" {
		resolved, err := exec.LookPath(configured)
		if err != nil {
			t.Fatalf("PICTOGREP_BROWSER is unavailable: %v", err)
		}
		browser = resolved
	} else {
		t.Skip("PICTOGREP_BROWSER is not set")
	}

	_, server := testHTTPServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, browser,
		"--headless=new",
		"--no-sandbox",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--user-data-dir="+t.TempDir(),
		"--virtual-time-budget=2500",
		"--dump-dom",
		server.URL+"/",
	)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("browser smoke test failed: %v", err)
	}
	html := string(output)
	for _, expected := range []string{`id="searchQuery"`, `id="imagesEmpty"`, "Welcome to Pictogrep", "navylily.tv/pictogrep"} {
		if !strings.Contains(html, expected) {
			t.Fatalf("rendered app is missing %q", expected)
		}
	}
	if strings.Contains(html, `id="imagesEmpty" hidden`) {
		t.Fatal("browser JavaScript did not finish loading the empty library")
	}
}

func TestUploadWorksWithoutPythonOrAI(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(t.TempDir(), "source.png")
	writeTestPNG(t, picture)
	data, _ := os.ReadFile(picture)
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/app/upload?name=My%20Picture.png", bytes.NewReader(data))
	request.Header.Set("Content-Type", "image/png")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	if response.StatusCode != 200 || value["ok"] != true {
		t.Fatalf("upload failed: status=%d %#v", response.StatusCode, value)
	}
	paths, _, _ := app.snapshot()
	if len(paths) != 1 {
		t.Fatalf("upload was not added to library: %#v", paths)
	}
	response, err = http.Get(server.URL + "/api/app/images?count=5")
	if err != nil {
		t.Fatal(err)
	}
	value = responseJSON(t, response)
	if value["total"].(float64) != 1 {
		t.Fatalf("uploaded image is not browsable: %#v", value)
	}
}

func TestUploadValidatesDataBeforeChangingLibrary(t *testing.T) {
	app, server := testHTTPServer(t)

	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/app/upload?name=fake.webp", bytes.NewReader([]byte{
		'R', 'I', 'F', 'F', 4, 0, 0, 0, 'W', 'E', 'B', 'P',
	}))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("fake WebP was accepted: status=%d %#v", response.StatusCode, value)
	}

	picture := filepath.Join(t.TempDir(), "source.png")
	writeTestPNG(t, picture)
	data, _ := os.ReadFile(picture)
	request, _ = http.NewRequest(http.MethodPost, server.URL+"/api/app/upload?name=source.png&folder=!!!", bytes.NewReader(data))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("invalid folder was accepted: status=%d %#v", response.StatusCode, value)
	}

	request, _ = http.NewRequest(http.MethodPost, server.URL+"/api/app/upload?name=wrong.jpg", bytes.NewReader(data))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("mismatched image type was accepted: status=%d %#v", response.StatusCode, value)
	}

	paths, _, _ := app.snapshot()
	entries, _ := os.ReadDir(app.libraryDir)
	if len(paths) != 0 || len(entries) != 0 {
		t.Fatalf("rejected uploads changed the library: paths=%#v entries=%d", paths, len(entries))
	}
}

func TestUploadRejectsUnsafeDecodedDimensions(t *testing.T) {
	app := testApplication(t)
	handler, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	picture := filepath.Join(t.TempDir(), "oversized.png")
	writeTestPNGDimensions(t, picture, maxDecodedImageDimension+1, 1)
	data, err := os.ReadFile(picture)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/app/upload?name=oversized.png", bytes.NewReader(data))
	response := httptest.NewRecorder()
	handler.appUpload(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unsafe upload was accepted: status=%d body=%s", response.Code, response.Body.String())
	}
	paths, _, _ := app.snapshot()
	entries, _ := os.ReadDir(app.libraryDir)
	if len(paths) != 0 || len(entries) != 0 {
		t.Fatalf("unsafe upload changed the library: paths=%#v entries=%d", paths, len(entries))
	}
}

func TestChunkedUploadWorks(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(t.TempDir(), "chunked.png")
	writeTestPNG(t, picture)
	data, _ := os.ReadFile(picture)
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/app/upload?name=chunked.png", bytes.NewReader(data))
	request.ContentLength = -1
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusOK || value["ok"] != true {
		t.Fatalf("chunked upload failed: status=%d %#v", response.StatusCode, value)
	}
	paths, _, _ := app.snapshot()
	if len(paths) != 1 {
		t.Fatalf("chunked upload missing from library: %#v", paths)
	}
}

func TestManualFoldersWorkWithoutAI(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	payload, _ := json.Marshal(map[string]any{"action": "add", "tag": "Mood Board", "imageId": stableImageID(picture)})
	response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	if response.StatusCode != 200 || value["tag"] != "mood-board" {
		t.Fatalf("tag failed: status=%d %#v", response.StatusCode, value)
	}
	response, err = http.Get(server.URL + "/api/app/images?tag=" + url.QueryEscape("mood-board"))
	if err != nil {
		t.Fatal(err)
	}
	value = responseJSON(t, response)
	if value["total"].(float64) != 1 {
		t.Fatalf("tagged image missing: %#v", value)
	}
}

// TestFolderIsARealDirectoryAFileManagerCanRead is Phase 2 of task #50: a
// folder must show its pictures as real entries on disk, not just an
// images.json a file manager can't see into.
func TestFolderIsARealDirectoryAFileManagerCanRead(t *testing.T) {
	if !symlinksWork(t) {
		t.Skip("this machine cannot create symlinks, so a folder stays an images.json manifest")
	}
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	payload, _ := json.Marshal(map[string]any{"action": "add", "tag": "Mood Board", "imageId": stableImageID(picture)})
	response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 {
		t.Fatalf("tag failed: status=%d", response.StatusCode)
	}
	directory := filepath.Join(app.tagsDir, "mood-board")
	if _, err := os.Stat(filepath.Join(directory, "images.json")); !os.IsNotExist(err) {
		t.Fatalf("images.json should not exist once the folder has a real entry: %v", err)
	}
	entries := collectionEntryPaths(t, directory)
	if len(entries) != 1 || entries[0] != picture {
		t.Fatalf("folder directory does not show the picture as a real entry: %#v", entries)
	}
}

// TestLegacyManifestOnlyFolderStillOpensAndMigratesOnWrite covers a folder
// left over from before Phase 2: only images.json, no symlinks. Reading it
// must still work, and the first write to it must replace the manifest with
// real entries instead of leaving both formats around.
func TestLegacyManifestOnlyFolderStillOpensAndMigratesOnWrite(t *testing.T) {
	if !symlinksWork(t) {
		t.Skip("this machine cannot create symlinks, so a folder stays an images.json manifest")
	}
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "legacy.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	directory := filepath.Join(app.tagsDir, "legacy-tag")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal([]string{picture})
	if err := os.WriteFile(filepath.Join(directory, "images.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(server.URL + "/api/app/images?tag=" + url.QueryEscape("legacy-tag"))
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	if value["total"].(float64) != 1 {
		t.Fatalf("manifest-only legacy folder did not open: %#v", value)
	}

	second := filepath.Join(app.libraryDir, "legacy-second.png")
	writeTestPNG(t, second)
	app.addPath(second)
	payload, _ := json.Marshal(map[string]any{"action": "add", "tag": "legacy-tag", "imageId": stableImageID(second)})
	response, err = http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 {
		t.Fatalf("adding to the legacy folder failed: status=%d", response.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(directory, "images.json")); !os.IsNotExist(err) {
		t.Fatalf("images.json should have been retired on the first write: %v", err)
	}
	entries := collectionEntryPaths(t, directory)
	if len(entries) != 2 {
		t.Fatalf("migrated folder should keep both pictures as real entries: %#v", entries)
	}
}

func TestPromptFolderUsesCachedSemanticEmbeddings(t *testing.T) {
	app, server := testHTTPServer(t)
	paths := []string{
		filepath.Join(app.libraryDir, "cat.png"),
		filepath.Join(app.libraryDir, "kitten.png"),
		filepath.Join(app.libraryDir, "car.png"),
	}
	records := map[string]embeddingRecord{}
	for index, path := range paths {
		writeTestPNG(t, path)
		app.addPath(path)
		vector := make([]float32, defaultEmbeddingModel.Dimensions)
		vector[0] = []float32{1, 0.8, 0.1}[index]
		vector[1] = []float32{0, 0.2, 0.9}[index]
		records[path] = embeddingRecord{Mtime: embeddingMtime(path), Vector: vector}
	}
	if err := app.updateEmbeddings(records); err != nil {
		t.Fatal(err)
	}
	query := make([]float32, defaultEmbeddingModel.Dimensions)
	query[0] = 1
	payload, _ := json.Marshal(map[string]any{
		"action": "fill", "model": defaultEmbeddingModel.Key, "tag": "Cats", "prompt": " cats ", "limit": 2, "vector": query,
	})
	response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	if response.StatusCode != http.StatusOK || value["tag"] != "cats" || value["added"].(float64) != 2 || value["matched"].(float64) != 2 {
		t.Fatalf("prompt folder failed: status=%d %#v", response.StatusCode, value)
	}
	response, err = http.Get(server.URL + "/api/app/images?tag=cats&count=10")
	if err != nil {
		t.Fatal(err)
	}
	value = responseJSON(t, response)
	images := value["images"].([]any)
	if len(images) != 2 || images[0].(map[string]any)["name"] != "cat.png" || images[1].(map[string]any)["name"] != "kitten.png" {
		t.Fatalf("prompt folder used the wrong ranking: %#v", images)
	}
}

func TestFoldersAPIIncludesNestedSourceStructure(t *testing.T) {
	app, server := testHTTPServer(t)
	source := t.TempDir()
	rootImage := filepath.Join(source, "root.png")
	firstImage := filepath.Join(source, "animals", "cat.png")
	deepImage := filepath.Join(source, "animals", "favorites", "sleeping.png")
	if err := os.MkdirAll(filepath.Dir(deepImage), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{rootImage, firstImage, deepImage} {
		writeTestPNG(t, path)
	}
	if err := app.indexFolders([]string{source}); err != nil {
		t.Fatal(err)
	}

	response, err := http.Get(server.URL + "/api/app/folders")
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	folders := value["folders"].([]any)
	if len(folders) != 3 {
		t.Fatalf("expected source and two nested folders, got %#v", folders)
	}
	for index, expected := range []struct {
		name  string
		value string
		depth float64
		count float64
	}{
		{filepath.Base(source), source, 0, 3},
		{"animals", filepath.Join(source, "animals"), 1, 2},
		{"favorites", filepath.Join(source, "animals", "favorites"), 2, 1},
	} {
		folder := folders[index].(map[string]any)
		if folder["name"] != expected.name || folder["value"] != expected.value || folder["depth"] != expected.depth || folder["count"] != expected.count {
			t.Fatalf("folder %d does not match hierarchy: %#v", index, folder)
		}
	}
}

func TestCanvasThumbnailIsGeneratedLocally(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "thumbnail.png")
	writeTestPNG(t, picture)
	original, err := os.ReadFile(picture)
	if err != nil {
		t.Fatal(err)
	}
	app.addPath(picture)
	id := stableImageID(picture)
	response, err := http.Get(server.URL + "/thumbnail/" + id + "?size=960")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "image/jpeg" || len(data) < 100 {
		t.Fatalf("thumbnail failed: status=%d type=%q bytes=%d", response.StatusCode, response.Header.Get("Content-Type"), len(data))
	}
	response, err = http.Get(server.URL + "/thumbnail/" + id + "?size=1920")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	cache, err := filepath.Glob(filepath.Join(app.thumbnailDir, "*.jpg"))
	if err != nil || len(cache) != 2 {
		t.Fatalf("preview sizes did not use separate cache entries: files=%#v err=%v", cache, err)
	}
	paths, _, _ := app.snapshot()
	if len(paths) != 1 || paths[0] != picture {
		t.Fatalf("thumbnail changed the library: %#v", paths)
	}
	after, err := os.ReadFile(picture)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("thumbnail changed original bytes: err=%v", err)
	}
}

func TestThumbnailRejectsImageThatChangedToUnsafeDimensions(t *testing.T) {
	app := testApplication(t)
	picture := filepath.Join(app.libraryDir, "changed-after-index.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	writeTestPNGDimensions(t, picture, maxDecodedImageDimension+1, 1)

	handler, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/thumbnail/"+stableImageID(picture), nil)
	response := httptest.NewRecorder()
	handler.routes().ServeHTTP(response, request)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unsafe thumbnail was decoded: status=%d body=%s", response.Code, response.Body.String())
	}
	cache, err := filepath.Glob(filepath.Join(app.thumbnailDir, "*.jpg"))
	if err != nil || len(cache) != 0 {
		t.Fatalf("unsafe thumbnail populated the cache: files=%#v err=%v", cache, err)
	}
}

func TestSafeImageDimensionsCapsPixelsAndEachDimension(t *testing.T) {
	if !safeImageDimensions(5000, 5000) {
		t.Fatal("image at the decoded-pixel limit was rejected")
	}
	if safeImageDimensions(5001, 5000) {
		t.Fatal("image over the decoded-pixel limit was accepted")
	}
	if safeImageDimensions(maxDecodedImageDimension+1, 1) {
		t.Fatal("image over the per-dimension limit was accepted")
	}
}

func TestDeleteImageRequiresConfirmationAndExactPath(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "delete-me.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	id := stableImageID(picture)
	tagPayload, _ := json.Marshal(map[string]any{"action": "add", "tag": "to-delete", "imageId": id})
	response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(tagPayload))
	if err != nil {
		t.Fatal(err)
	}
	_ = responseJSON(t, response)

	deleteRequest, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/app/images/"+id, bytes.NewBufferString(`{"path":`+strconv.Quote(picture)+`}`))
	deleteRequest.Header.Set("Content-Type", "application/json")
	response, err = http.DefaultClient.Do(deleteRequest)
	if err != nil {
		t.Fatal(err)
	}
	if result := responseJSON(t, response); response.StatusCode != http.StatusForbidden || result["ok"] != false {
		t.Fatalf("unconfirmed deletion was accepted: status=%d %#v", response.StatusCode, result)
	}
	if _, err := os.Stat(picture); err != nil {
		t.Fatalf("unconfirmed deletion changed file: %v", err)
	}

	deleteRequest, _ = http.NewRequest(http.MethodDelete, server.URL+"/api/app/images/"+id, bytes.NewBufferString(`{"path":"/wrong/image.png"}`))
	deleteRequest.Header.Set("Content-Type", "application/json")
	deleteRequest.Header.Set("X-Pictogrep-Action", "delete-image")
	response, err = http.DefaultClient.Do(deleteRequest)
	if err != nil {
		t.Fatal(err)
	}
	if result := responseJSON(t, response); response.StatusCode != http.StatusConflict || result["ok"] != false {
		t.Fatalf("stale delete target was accepted: status=%d %#v", response.StatusCode, result)
	}

	deleteRequest, _ = http.NewRequest(http.MethodDelete, server.URL+"/api/app/images/"+id, bytes.NewBufferString(`{"path":`+strconv.Quote(picture)+`}`))
	deleteRequest.Header.Set("Content-Type", "application/json")
	deleteRequest.Header.Set("X-Pictogrep-Action", "delete-image")
	response, err = http.DefaultClient.Do(deleteRequest)
	if err != nil {
		t.Fatal(err)
	}
	if result := responseJSON(t, response); response.StatusCode != http.StatusOK || result["deleted"] != true {
		t.Fatalf("confirmed deletion failed: status=%d %#v", response.StatusCode, result)
	}
	if _, err := os.Stat(picture); !os.IsNotExist(err) {
		t.Fatalf("confirmed deletion left original file: %v", err)
	}
	paths, _, _ := app.snapshot()
	if len(paths) != 0 {
		t.Fatalf("confirmed deletion left library state: %#v", paths)
	}
	for _, remaining := range collectionEntryPaths(t, filepath.Join(app.tagsDir, "to-delete")) {
		if remaining == picture {
			t.Fatalf("confirmed deletion left collection reference to %s", picture)
		}
	}
}

func TestBadTagRequestsHaveNoSideEffects(t *testing.T) {
	app, server := testHTTPServer(t)
	for _, payload := range []string{
		`{"action":"unknown","tag":"ghost"}`,
		`{"action":"create","tag":"ghost"} {}`,
		`{"action":"fill","model":"` + defaultEmbeddingModel.Key + `","tag":"ghost","prompt":"cats","vector":[1]}`,
	} {
		response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewBufferString(payload))
		if err != nil {
			t.Fatal(err)
		}
		if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
			t.Fatalf("bad tag request was accepted: status=%d %#v", response.StatusCode, value)
		}
	}
	if _, err := os.Stat(filepath.Join(app.tagsDir, "ghost")); !os.IsNotExist(err) {
		t.Fatalf("bad request created a folder: %v", err)
	}
}

func TestDecodeJSONEnforcesBodyLimit(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"ok":true} padded`))
	var value map[string]any
	if err := decodeJSON(request, &value, 12); err == nil {
		t.Fatal("oversized JSON request was accepted")
	}
}

func TestReferencesAndBoardsRejectInvalidImageData(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)

	invalidReference, _ := json.Marshal(map[string]any{
		"dataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not an image")),
		"name":    "fake.png",
	})
	response, err := http.Post(server.URL+"/api/references", "application/json", bytes.NewReader(invalidReference))
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("invalid reference was accepted: status=%d %#v", response.StatusCode, value)
	}

	data, _ := os.ReadFile(picture)
	invalidBoard, _ := json.Marshal(map[string]any{
		"dataUrl":    "data:image/png;base64," + base64.StdEncoding.EncodeToString(data),
		"hasDrawing": true,
		"aspect":     "../../escape",
		"index":      1,
		"imageName":  "reference.png",
		"imageId":    stableImageID(picture),
	})
	response, err = http.Post(server.URL+"/api/save", "application/json", bytes.NewReader(invalidBoard))
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("invalid board aspect was accepted: status=%d %#v", response.StatusCode, value)
	}

	references, _ := os.ReadDir(app.referenceDir)
	boards, _ := os.ReadDir(app.boardsDir)
	boardFiles := 0
	for _, entry := range boards {
		if !entry.IsDir() {
			boardFiles++
		}
	}
	if len(references) != 0 || boardFiles != 0 {
		t.Fatalf("rejected image data changed files: references=%d boards=%d", len(references), boardFiles)
	}
}

func TestStoryboardSavesUseStableImageIdentity(t *testing.T) {
	app := testApplication(t)
	server, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	handler := server.routes()
	firstDirectory := t.TempDir()
	secondDirectory := t.TempDir()
	first := filepath.Join(firstDirectory, "reference.png")
	second := filepath.Join(secondDirectory, "reference.png")
	writeTestPNG(t, first)
	writeTestPNG(t, second)
	app.addPath(first)
	app.addPath(second)

	drawing, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(drawing)
	savedFiles := map[string]string{}
	for _, source := range []string{first, second} {
		payload, _ := json.Marshal(map[string]any{
			"dataUrl": dataURL, "hasDrawing": true, "aspect": "16:9", "index": 1,
			"imageName": filepath.Base(source), "imageId": stableImageID(source),
		})
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/save", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var value map[string]any
		if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || value["ok"] != true {
			t.Fatalf("storyboard save failed: status=%d %#v", response.Code, value)
		}
		filename := value["file"].(string)
		if !strings.Contains(filename, stableImageID(source)) {
			t.Fatalf("storyboard filename %q does not contain stable image ID", filename)
		}
		if _, duplicate := savedFiles[filename]; duplicate {
			t.Fatalf("same-named images used the same storyboard filename %q", filename)
		}
		savedFiles[filename] = source
	}

	for filename, source := range savedFiles {
		board, err := os.ReadFile(filepath.Join(app.boardsDir, filename))
		if err != nil || !bytes.Equal(board, drawing) {
			t.Fatalf("saved storyboard %q is missing or corrupt: err=%v", filename, err)
		}
		metadataPath := filepath.Join(app.boardsDir, strings.TrimSuffix(filename, ".png")+".json")
		metadataData, err := os.ReadFile(metadataPath)
		if err != nil {
			t.Fatal(err)
		}
		var metadata map[string]any
		if err := json.Unmarshal(metadataData, &metadata); err != nil || metadata["source"] != source {
			t.Fatalf("storyboard metadata %q does not identify %q: %#v err=%v", metadataPath, source, metadata, err)
		}
	}

	// Saving the same board again replaces its contents through a temporary file
	// while keeping the stable identity-based filename.
	replacement, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(drawing, replacement) {
		t.Fatal("storyboard replacement fixture unexpectedly matches the original")
	}
	payload, _ := json.Marshal(map[string]any{
		"dataUrl":    "data:image/png;base64," + base64.StdEncoding.EncodeToString(replacement),
		"hasDrawing": true, "aspect": "16:9", "index": 1,
		"imageName": filepath.Base(first), "imageId": stableImageID(first),
	})
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/save", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var value map[string]any
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || value["ok"] != true {
		t.Fatalf("storyboard replacement failed: status=%d %#v", response.Code, value)
	}
	filename, ok := value["file"].(string)
	if !ok || filename == "" {
		t.Fatalf("storyboard replacement returned no filename: %#v", value)
	}
	board, err := os.ReadFile(filepath.Join(app.boardsDir, filename))
	if err != nil || !bytes.Equal(board, replacement) {
		t.Fatalf("atomic storyboard replacement failed: status=%d file=%q err=%v", response.Code, filename, err)
	}
	temporaryFiles, err := filepath.Glob(filepath.Join(app.boardsDir, ".*.tmp"))
	if err != nil || len(temporaryFiles) != 0 {
		t.Fatalf("storyboard save left temporary files behind: files=%#v err=%v", temporaryFiles, err)
	}
}

func TestStoryboardNavigationWaitsForActiveSave(t *testing.T) {
	source, err := embeddedFiles.ReadFile("web/practice.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(source)
	for _, expected := range []string{
		"while (activeSavePromise)",
		"await activeSavePromise",
		"return dirty ? saveCurrent(showStatus) : saved",
		"window.addEventListener('beforeunload'",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("storyboard save serialization is missing %q", expected)
		}
	}
	if strings.Contains(html, "if (saving) {\n        saveAgain = true;\n        return true;") {
		t.Fatal("storyboard still reports success before an active save finishes")
	}
}

func TestNativeSemanticIndexRoundTrip(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)

	response, err := http.Get(server.URL + "/api/app/ai")
	if err != nil {
		t.Fatal(err)
	}
	state := responseJSON(t, response)
	missing := state["missing"].([]any)
	if len(missing) != 1 {
		t.Fatalf("expected one missing embedding: %#v", state)
	}
	item := missing[0].(map[string]any)
	if item["id"] != stableImageID(picture) || item["url"] != embeddingPreviewURL(stableImageID(picture)) ||
		item["originalUrl"] != "/image/"+stableImageID(picture) {
		t.Fatalf("missing embedding did not use its stable image URL: %#v", item)
	}
	vector := make([]float32, defaultEmbeddingModel.Dimensions)
	vector[0] = 1
	payload, _ := json.Marshal(map[string]any{"model": defaultEmbeddingModel.Key, "items": []any{map[string]any{
		"path": picture, "mtime": int64(item["mtime"].(float64)), "vector": vector,
	}}})
	response, err = http.Post(server.URL+"/api/app/ai/embeddings", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != 200 || value["saved"].(float64) != 1 {
		t.Fatalf("embedding save failed: %#v", value)
	}
	reloaded, err := newApplication()
	if err != nil {
		t.Fatal(err)
	}
	if missing := reloaded.missingEmbeddings(nil); len(missing) != 0 {
		t.Fatalf("saved embedding did not survive restart: %#v", missing)
	}
	payload, _ = json.Marshal(map[string]any{"model": defaultEmbeddingModel.Key, "vector": vector, "limit": 10})
	response, err = http.Post(server.URL+"/api/app/ai/search", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	result := responseJSON(t, response)
	if response.StatusCode != 200 || len(result["images"].([]any)) != 1 {
		t.Fatalf("semantic search failed: %#v", result)
	}
}

func TestFullReindexRequiresConfirmationAndClearsEmbeddings(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	vector := make([]float32, defaultEmbeddingModel.Dimensions)
	vector[0] = 1
	if err := app.updateEmbeddings(map[string]embeddingRecord{
		picture: {Mtime: embeddingMtime(picture), Vector: vector},
	}); err != nil {
		t.Fatal(err)
	}

	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/app/ai/reindex", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusForbidden || value["ok"] != false {
		t.Fatalf("unconfirmed full reindex was accepted: status=%d %#v", response.StatusCode, value)
	}
	if missing := app.missingEmbeddings(nil); len(missing) != 0 {
		t.Fatalf("unconfirmed reindex changed embeddings: %#v", missing)
	}

	request, _ = http.NewRequest(http.MethodPost, server.URL+"/api/app/ai/reindex", nil)
	request.Header.Set("X-Pictogrep-Action", "rebuild-search-index")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	if response.StatusCode != http.StatusOK || value["cleared"] != float64(1) || value["total"] != float64(1) {
		t.Fatalf("full reindex failed: status=%d %#v", response.StatusCode, value)
	}
	missing := app.missingEmbeddings(nil)
	if len(missing) != 1 || missing[0]["path"] != picture {
		t.Fatalf("full reindex did not queue the complete library: %#v", missing)
	}
}

func TestLegacyEmbeddingTimestampIsUpgraded(t *testing.T) {
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	vector := make([]float32, defaultEmbeddingModel.Dimensions)
	vector[0] = 1
	payload, _ := json.Marshal(map[string]any{"model": defaultEmbeddingModel.Key, "items": []any{map[string]any{
		"path": picture, "mtime": embeddingMtime(picture) / 1000, "vector": vector,
	}}})
	response, err := http.Post(server.URL+"/api/app/ai/embeddings", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusOK || value["saved"].(float64) != 1 {
		t.Fatalf("legacy timestamp was rejected: status=%d %#v", response.StatusCode, value)
	}
	if missing := app.missingEmbeddings(nil); len(missing) != 0 {
		t.Fatalf("legacy timestamp was not normalized: %#v", missing)
	}
}

func TestRelatedImagesUseCachedSemanticEmbeddings(t *testing.T) {
	app, server := testHTTPServer(t)
	paths := []string{
		filepath.Join(app.libraryDir, "reference.png"),
		filepath.Join(app.libraryDir, "closest.png"),
		filepath.Join(app.libraryDir, "different.png"),
	}
	records := map[string]embeddingRecord{}
	for index, path := range paths {
		writeTestPNG(t, path)
		app.addPath(path)
		vector := make([]float32, defaultEmbeddingModel.Dimensions)
		vector[0] = []float32{1, 0.9, 0.1}[index]
		vector[1] = []float32{0, 0.1, 0.9}[index]
		records[path] = embeddingRecord{Mtime: embeddingMtime(path), Vector: vector}
	}
	if err := app.updateEmbeddings(records); err != nil {
		t.Fatal(err)
	}

	response, err := http.Get(server.URL + "/api/app/related/" + stableImageID(paths[0]) + "?limit=2")
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	images := value["images"].([]any)
	if response.StatusCode != http.StatusOK || value["ready"] != true || len(images) != 2 {
		t.Fatalf("related images were not returned: status=%d %#v", response.StatusCode, value)
	}
	first := images[0].(map[string]any)
	if first["name"] != "closest.png" || first["id"] == stableImageID(paths[0]) {
		t.Fatalf("closest image was not ranked first or source was included: %#v", images)
	}
}

func TestStableImageIDDoesNotChangeWhenIndexOrderChanges(t *testing.T) {
	app, server := testHTTPServer(t)
	first := filepath.Join(app.libraryDir, "first.png")
	second := filepath.Join(app.libraryDir, "second.png")
	writeTestPNG(t, first)
	writeTestPNG(t, second)
	app.addPath(first)
	app.addPath(second)
	id := stableImageID(first)

	app.mu.Lock()
	app.paths[0], app.paths[1] = app.paths[1], app.paths[0]
	app.mu.Unlock()

	response, err := http.Get(server.URL + "/api/app/images/" + id)
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	image := value["image"].(map[string]any)
	if response.StatusCode != http.StatusOK || image["name"] != "first.png" || image["id"] != id {
		t.Fatalf("stable ID targeted the wrong image after reorder: status=%d %#v", response.StatusCode, value)
	}
}

func TestPortugueseLocaleHasEveryEnglishKey(t *testing.T) {
	locales := map[string]map[string]string{}
	for _, name := range []string{"en", "pt-BR"} {
		data, err := embeddedFiles.ReadFile("web/i18n/locales/" + name + ".json")
		locale := map[string]string{}
		if err != nil || json.Unmarshal(data, &locale) != nil {
			t.Fatalf("could not read %s locale: %v", name, err)
		}
		locales[name] = locale
	}
	for key := range locales["en"] {
		if locales["pt-BR"][key] == "" {
			t.Errorf("Portuguese locale is missing %q", key)
		}
	}
	for key := range locales["pt-BR"] {
		if locales["en"][key] == "" {
			t.Errorf("English locale is missing %q", key)
		}
	}
	if got := locales["pt-BR"]["pinterest.title"]; got != "Importar do Pinterest" {
		t.Errorf("Pinterest title was not translated: %q", got)
	}
}

func TestBrowserLocalizationKeysExist(t *testing.T) {
	data, err := embeddedFiles.ReadFile("web/i18n/locales/en.json")
	if err != nil {
		t.Fatal(err)
	}
	locale := map[string]string{}
	if err := json.Unmarshal(data, &locale); err != nil {
		t.Fatal(err)
	}
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`data-i18n(?:-[a-z-]+)?="([a-z0-9_.-]+)"`),
		regexp.MustCompile(`\bt\(["']([a-z0-9_.-]+)["']`),
	}
	for _, name := range []string{"web/index.html", "web/practice.html", "web/app.js", "web/onboarding.js"} {
		source, err := embeddedFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, pattern := range patterns {
			for _, match := range pattern.FindAllSubmatch(source, -1) {
				key := string(match[1])
				if locale[key] == "" {
					t.Errorf("%s uses missing localization key %q", name, key)
				}
			}
		}
	}
}

func TestSemanticQueryCacheRoundTrip(t *testing.T) {
	_, server := testHTTPServer(t)
	response, err := http.Get(server.URL + "/api/app/ai/query?q=red%20car")
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusOK || value["cached"] != false {
		t.Fatalf("unexpected initial query cache: status=%d %#v", response.StatusCode, value)
	}
	vector := make([]float32, defaultEmbeddingModel.Dimensions)
	vector[4] = 1
	payload, _ := json.Marshal(map[string]any{"model": defaultEmbeddingModel.Key, "query": "  Red   Car ", "vector": vector})
	response, err = http.Post(server.URL+"/api/app/ai/query", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if value := responseJSON(t, response); response.StatusCode != http.StatusOK || value["cached"] != true || value["query"] != "red car" {
		t.Fatalf("query cache save failed: status=%d %#v", response.StatusCode, value)
	}
	response, err = http.Get(server.URL + "/api/app/ai/query?q=RED%20%20CAR")
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	cached := value["vector"].([]any)
	if response.StatusCode != http.StatusOK || value["cached"] != true || len(cached) != defaultEmbeddingModel.Dimensions || cached[4].(float64) != 1 {
		t.Fatalf("query cache lookup failed: status=%d %#v", response.StatusCode, value)
	}
}

func postTagAction(t *testing.T, serverURL string, payload map[string]any) (*http.Response, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(payload)
	response, err := http.Post(serverURL+"/api/app/tags", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return response, responseJSON(t, response)
}

func TestImagePagesCoverTheLibraryWithoutRepeating(t *testing.T) {
	app, server := testHTTPServer(t)
	folder := t.TempDir()
	for index := 0; index < 12; index++ {
		picture := filepath.Join(folder, "picture-"+strconv.Itoa(index)+".png")
		writeTestPNG(t, picture)
		app.addPath(picture)
	}

	seen := map[string]bool{}
	seed := ""
	for offset := 0; offset < 12; offset += 5 {
		response, err := http.Get(server.URL + "/api/app/images?mode=random&count=5&offset=" + strconv.Itoa(offset) + "&seed=" + seed)
		if err != nil {
			t.Fatal(err)
		}
		value := responseJSON(t, response)
		if value["total"].(float64) != 12 {
			t.Fatalf("wrong total: %#v", value["total"])
		}
		seed = strconv.FormatInt(int64(value["seed"].(float64)), 10)
		for _, entry := range value["images"].([]any) {
			name := entry.(map[string]any)["name"].(string)
			if seen[name] {
				t.Fatalf("page at offset %d repeated %s", offset, name)
			}
			seen[name] = true
		}
	}
	if len(seen) != 12 {
		t.Fatalf("paging skipped pictures: saw %d of 12", len(seen))
	}
}

func TestUnsortedModeSkipsPicturesAlreadyInFolders(t *testing.T) {
	app, server := testHTTPServer(t)
	folder := t.TempDir()
	sorted := filepath.Join(folder, "sorted.png")
	loose := filepath.Join(folder, "loose.png")
	writeTestPNG(t, sorted)
	writeTestPNG(t, loose)
	app.addPath(sorted)
	app.addPath(loose)
	if _, value := postTagAction(t, server.URL, map[string]any{"action": "add", "tag": "cats", "imageId": stableImageID(sorted)}); value["ok"] != true {
		t.Fatalf("could not tag picture: %#v", value)
	}

	response, err := http.Get(server.URL + "/api/app/images?mode=unsorted&count=50")
	if err != nil {
		t.Fatal(err)
	}
	value := responseJSON(t, response)
	images := value["images"].([]any)
	if value["total"].(float64) != 1 || len(images) != 1 || images[0].(map[string]any)["name"] != "loose.png" {
		t.Fatalf("unsorted returned tagged pictures: %#v", value)
	}
}

func TestMergingFoldersKeepsTheDraggedName(t *testing.T) {
	app, server := testHTTPServer(t)
	folder := t.TempDir()
	first := filepath.Join(folder, "first.png")
	second := filepath.Join(folder, "second.png")
	writeTestPNG(t, first)
	writeTestPNG(t, second)
	app.addPath(first)
	app.addPath(second)
	postTagAction(t, server.URL, map[string]any{"action": "add", "tag": "keep", "imageId": stableImageID(first)})
	postTagAction(t, server.URL, map[string]any{"action": "add", "tag": "gone", "imageId": stableImageID(second)})

	response, value := postTagAction(t, server.URL, map[string]any{"action": "merge", "tag": "keep", "into": "gone"})
	if response.StatusCode != http.StatusOK || value["tag"] != "keep" || value["count"].(float64) != 2 {
		t.Fatalf("merge failed: status=%d %#v", response.StatusCode, value)
	}
	if _, err := os.Stat(filepath.Join(app.tagsDir, "gone")); !os.IsNotExist(err) {
		t.Fatalf("merge left the folder it swallowed: %v", err)
	}
	handler, _ := newServer(app)
	merged := handler.collectionImages("keep")
	if len(merged) != 2 {
		t.Fatalf("merged folder is missing pictures: %#v", merged)
	}
	for _, picture := range []string{first, second} {
		if _, err := os.Stat(picture); err != nil {
			t.Fatalf("merge touched an original picture: %v", err)
		}
	}
}

func TestDeletingAFolderKeepsThePicturesOnDisk(t *testing.T) {
	app, server := testHTTPServer(t)
	folder := t.TempDir()
	picture := filepath.Join(folder, "kept.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	postTagAction(t, server.URL, map[string]any{"action": "add", "tag": "temporary", "imageId": stableImageID(picture)})

	response, value := postTagAction(t, server.URL, map[string]any{"action": "delete", "tag": "temporary"})
	if response.StatusCode != http.StatusOK || value["deleted"] != true {
		t.Fatalf("delete failed: status=%d %#v", response.StatusCode, value)
	}
	if _, err := os.Stat(filepath.Join(app.tagsDir, "temporary")); !os.IsNotExist(err) {
		t.Fatalf("delete left the folder: %v", err)
	}
	if _, err := os.Stat(picture); err != nil {
		t.Fatalf("delete removed the original picture: %v", err)
	}
}

func TestDeletingAFolderWithSubfoldersIsRefused(t *testing.T) {
	app, server := testHTTPServer(t)
	postTagAction(t, server.URL, map[string]any{"action": "create", "tag": "parent"})
	postTagAction(t, server.URL, map[string]any{"action": "create", "tag": "parent/child"})

	response, value := postTagAction(t, server.URL, map[string]any{"action": "delete", "tag": "parent"})
	if response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("delete removed a folder with subfolders: status=%d %#v", response.StatusCode, value)
	}
	if _, err := os.Stat(filepath.Join(app.tagsDir, "parent", "child")); err != nil {
		t.Fatalf("refused delete still changed the folders: %v", err)
	}
}

func TestMovingAFolderPreservesNestedPicturesAndRejectsDescendantTarget(t *testing.T) {
	app, server := testHTTPServer(t)
	folder := t.TempDir()
	picture := filepath.Join(folder, "reference.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	postTagAction(t, server.URL, map[string]any{"action": "create", "tag": "work/source"})
	postTagAction(t, server.URL, map[string]any{"action": "add", "tag": "work/source", "imageId": stableImageID(picture)})

	response, value := postTagAction(t, server.URL, map[string]any{"action": "rename", "tag": "work/source", "into": "archive/source"})
	if response.StatusCode != http.StatusOK || value["tag"] != "archive/source" {
		t.Fatalf("move failed: status=%d %#v", response.StatusCode, value)
	}
	moved, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	if got := moved.collectionImages("archive/source"); len(got) != 1 || got[0] != picture {
		t.Fatalf("move lost folder membership: %#v", got)
	}

	response, value = postTagAction(t, server.URL, map[string]any{"action": "rename", "tag": "archive/source", "into": "archive/source/child"})
	if response.StatusCode != http.StatusBadRequest || value["ok"] != false {
		t.Fatalf("descendant move was not refused: status=%d %#v", response.StatusCode, value)
	}
}

// The phone interface is wired into the page by rewriting it, so the strings
// being rewritten are load-bearing. Edit index.html without knowing that and
// the Android build loses Material 3 in silence: the app still works, still
// serves, and simply looks like the desktop again.
func TestTheAndroidPageGetsItsOwnInterface(t *testing.T) {
	page, err := embeddedFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatalf("reading the page: %v", err)
	}

	phone := string(rewriteForPhone(page))
	for _, want := range []string{
		`<html lang="en" class="is-phone">`,
		`href="/assets/m3.css"`,
		`src="/assets/phone.js"`,
	} {
		if !strings.Contains(phone, want) {
			t.Errorf("the phone page is missing %s", want)
		}
	}

	// Once each, and the desktop page untouched by any of it.
	if n := strings.Count(phone, "/assets/m3.css"); n != 1 {
		t.Errorf("the stylesheet is linked %d times, want 1", n)
	}
	if strings.Contains(string(page), "is-phone") {
		t.Error("index.html names the phone class itself, so the rewrite is not the only way in")
	}
}

// The app build ships without the board importer, and this is the check that
// says so about the page rather than about the code that builds it. See
// platform_mobile.go: the risk being avoided is a store takedown months after
// release, which is not a thing anyone gets to fix afterwards.
func TestTheAndroidPageHasNoBoardImporter(t *testing.T) {
	page, err := embeddedFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatalf("reading the page: %v", err)
	}
	phone := string(rewriteForPhone(page))

	// Nothing to read. The desktop page says the name a dozen times, so this
	// also proves the rewrite ran at all.
	if text := strings.ToLower(string(visibleText([]byte(phone)))); strings.Contains(text, "pinterest") {
		t.Error("the phone page says Pinterest somewhere a user can read it")
	}
	if !strings.Contains(strings.ToLower(string(visibleText(page))), "pinterest") {
		t.Skip("index.html no longer mentions Pinterest at all, so this test proves nothing")
	}

	// Nothing to press, either: the settings rows the boards were managed from
	// are empty.
	for _, gone := range []string{
		`data-i18n="pinterest.legacy_title"`,
		`data-i18n="plugins.pinterest_help"`,
		`data-i18n="pinterest.auto_sync"`,
	} {
		if strings.Contains(phone, gone) {
			t.Errorf("the phone page still carries %s", gone)
		}
	}

	// The ids survive as empty stubs, because app.js writes to them on every
	// state update and is the same file on both platforms.
	for _, kept := range []string{
		`id="pinterestPluginToggle"`, `id="pinterestAutoSyncToggle"`, `id="pinterestBoardList"`,
	} {
		if !strings.Contains(phone, kept) {
			t.Errorf("%s is gone from the phone page, which is a TypeError in app.js", kept)
		}
	}

	// The menu entry keeps its label. #showPinterest has a misleading id but is
	// the link importer's, and app.js hides it on its own when the plugin
	// reports disabled. Emptying it by name is how the phone ended up showing a
	// blank menu row once already, so this asserts the label is still there.
	if want := `id="showPinterest" data-i18n="web.title" hidden>Import from a link<`; !strings.Contains(phone, want) {
		t.Errorf("the phone page lost the label on %s", want)
	}

	// The empty library's primary button is the pairing screen, not an importer.
	// A library reaches a phone from a desktop that has one.
	if !strings.Contains(phone, `id="emptyConnectPhone"`) {
		t.Error("the phone's empty library has no Connect to computer button")
	}
	if strings.Contains(phone, `id="emptyPinterestPhone"`) {
		t.Error("the phone still carries the importer button on an empty library")
	}
}

// The general link importer is not in the app build either: see
// platform_mobile.go. Same shape as the board importer above, and the same
// reason, which is that a page sweeper on a schedule is what the terms of
// service clause in Play's Device and Network Abuse policy is about.
func TestTheAndroidPageHasNoLinkImporter(t *testing.T) {
	page, err := embeddedFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatalf("reading the page: %v", err)
	}
	phone := string(rewriteForPhone(page))

	// Nothing to press: the panel and every way into it are empty.
	for _, gone := range []string{
		`data-i18n="web.page_link"`,   // the address field's label
		`data-i18n="web.backfill"`,    // "everything posted so far"
		`data-i18n="web.follow"`,      // "check daily for new pictures"
		`data-i18n="web.plugin_help"`, // both settings rows
		`data-i18n="web.auto_sync"`,
		`data-i18n="web.open_panel"`, // the way in, from the Plugins screen
	} {
		if strings.Contains(phone, gone) {
			t.Errorf("the phone page still carries %s", gone)
		}
	}

	// The ids survive as empty stubs, because app.js writes to them on every
	// state update and is the same file on both platforms.
	// hollowElement keeps every id that was inside as an empty hidden span, so
	// #webSourceURL survives as a stub with no field, no label and nothing to
	// type into. That is the point: app.js writes to it on every state update.
	for _, kept := range []string{
		`id="webSection"`, `id="webPluginToggle"`, `id="webAutoSyncToggle"`,
		`id="webImportRow"`, `id="webSourceSummary"`, `id="webSourceURL"`,
	} {
		if !strings.Contains(phone, kept) {
			t.Errorf("%s is gone from the phone page, which is a TypeError in app.js", kept)
		}
	}

	// Pasting a link to ONE picture is a different route (/api/app/import-url)
	// and stays: that is what a browser does with "save image", and it is how a
	// picture gets into a phone library without a computer.
	if !strings.Contains(phone, `id="pasteURLForm"`) {
		t.Error("paste a picture's link went out with the importer")
	}

	// The rest of the page is untouched: the web importer shares the panel's
	// stylesheet and its help strings, and hollowing it out too would take the
	// share sheet's own destination with it.
	if !strings.Contains(phone, `id="webSection"`) {
		t.Error("the web importer went out with the board importer")
	}
}

// Turning an id back into a path is on the path of every thumbnail request, so
// it is cached. A cache that outlives the library it was built from is worse
// than the linear scan it replaced: it answers with a picture that has been
// removed, and the user gets a thumbnail for a file that is no longer theirs.
func TestTheImageIndexDiesWithTheLibraryItWasBuiltFrom(t *testing.T) {
	app, _ := testHTTPServer(t)
	handler, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}

	folder := t.TempDir()
	first := filepath.Join(folder, "first.png")
	second := filepath.Join(folder, "second.png")
	writeTestPNG(t, first)
	writeTestPNG(t, second)
	app.addPath(first)
	app.addPath(second)

	firstID, secondID := stableImageID(first), stableImageID(second)

	// Ask once, which builds the index.
	if path, found := handler.imagePathByID(firstID); !found || path != first {
		t.Fatalf("first lookup gave %q, %v", path, found)
	}
	if path, found := handler.imagePathByID(secondID); !found || path != second {
		t.Fatalf("second lookup gave %q, %v", path, found)
	}

	// Now take one away. The library has changed underneath a cache that has
	// already been built and would otherwise still be holding the answer.
	if err := app.removePath(first); err != nil {
		t.Fatal(err)
	}
	if path, found := handler.imagePathByID(firstID); found {
		t.Errorf("a removed picture is still being served as %q", path)
	}
	if path, found := handler.imagePathByID(secondID); !found || path != second {
		t.Errorf("the picture that stayed was lost: %q, %v", path, found)
	}

	// And adding one is seen without anything being told to rebuild.
	third := filepath.Join(folder, "third.png")
	writeTestPNG(t, third)
	app.addPath(third)
	if path, found := handler.imagePathByID(stableImageID(third)); !found || path != third {
		t.Errorf("a picture added after the index was built is missing: %q, %v", path, found)
	}
}

// The decode budget is the only thing standing between a screen of thumbnails
// and a phone killing the server for using too much memory, so it has to admit
// work in the right order and, above all, never wedge.
func TestTheDecodeBudgetLetsBigPicturesThroughWithoutDeadlocking(t *testing.T) {
	done := make(chan string, 3)

	budget := newPixelBudget(10)

	// A picture larger than the entire budget still has to be decodable, or it
	// is a thumbnail that can never be made. It waits for an empty budget and
	// then runs alone.
	budget.acquire(100)
	go func() {
		budget.release(100)
		done <- "huge"
	}()
	if got := <-done; got != "huge" {
		t.Fatalf("unexpected order: %s", got)
	}

	// Two that fit together do not wait for each other.
	budget.acquire(4)
	budget.acquire(4)
	budget.release(4)
	budget.release(4)

	// One that does not fit waits until there is room, rather than proceeding
	// and blowing the ceiling the budget exists to hold.
	budget.acquire(8)
	waiting := make(chan struct{})
	go func() {
		close(waiting)
		budget.acquire(8) // does not fit alongside the 8 already out
		done <- "second"
		budget.release(8)
	}()
	<-waiting

	select {
	case got := <-done:
		t.Fatalf("%s was let through while the budget was full", got)
	case <-time.After(50 * time.Millisecond):
	}

	budget.release(8)
	select {
	case got := <-done:
		if got != "second" {
			t.Fatalf("unexpected waiter: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("releasing the budget did not wake the picture waiting for it")
	}
}

// Deleting a picture used to leave a broken link behind in every folder it
// was in: deleteImage removes the file first, and unlinkTag resolved folder
// entries with EvalSymlinks, which fails on a link whose target is already
// gone. Now that a folder is a directory someone opens in a file manager, a
// pile of broken links is what they would see.
func TestDeletingAPictureLeavesNoBrokenLinkInItsFolders(t *testing.T) {
	if !symlinksWork(t) {
		t.Skip("this machine cannot create symlinks, so a folder stays an images.json manifest")
	}
	app, server := testHTTPServer(t)
	picture := filepath.Join(app.libraryDir, "doomed.png")
	writeTestPNG(t, picture)
	app.addPath(picture)
	payload, _ := json.Marshal(map[string]any{"action": "add", "tag": "Keep", "imageId": stableImageID(picture)})
	response, err := http.Post(server.URL+"/api/app/tags", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 {
		t.Fatalf("tag failed: status=%d", response.StatusCode)
	}
	directory := filepath.Join(app.tagsDir, "keep")
	if entries := collectionEntryPaths(t, directory); len(entries) != 1 {
		t.Fatalf("the picture did not land in the folder: %#v", entries)
	}

	// Exactly what deleteImage does: the file goes first, then the folders are
	// told about it.
	if err := os.Remove(picture); err != nil {
		t.Fatal(err)
	}
	handler, err := newServer(app)
	if err != nil {
		t.Fatal(err)
	}
	if !handler.unlinkTag("keep", picture) {
		t.Fatal("unlinkTag did not report removing the deleted picture")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "images.json" {
			t.Fatalf("a broken link was left behind in the folder: %s", entry.Name())
		}
	}
}
